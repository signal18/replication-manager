// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/gtid"
	"github.com/signal18/replication-manager/utils/state"
)

// The saved master (#2508, rule 3): the master role survives a restart of replication-manager.
// The master is saved in the cluster's state as lastMaster (clusterstate.json, written by the
// config-sync gate only, T25; it changes at a failover or a switchover, T17): the field Galera
// already reads for its full start, kept here on the master of the replicated targets whenever one
// is armed or changes. A start or a reload forgets the master: before any other arming, the
// discovery re-declares the saved one when nothing it reads shows that the master changed
// meanwhile, and drops it when something does. The proof rule of #2508 alone left a cluster whose
// replicas were down with no master after a restart (preprod DR, 2026-12-12: master db1 up, its
// only replica down, ERR00012 and ERR00021).
// See doc/implementation/cluster/FIRST_MASTER_ARMING.md, "The saved master".

// savedMasterNoticeHold is how long the state of a re-declaration, of an upgrade's first master or
// of a saved master dropped stays open (raised again at every pass): long enough to be seen after
// a restart. A contested saved master (ERR00146) stays open while its decision is owed.
const savedMasterNoticeHold = 10 * time.Minute

// savedMasterVerdictWaits is how many passes the decision waits for a server whose check has not
// reached a verdict (a new monitor reads its server at the second pass; a check past its deadline
// ends at the connect timeout); then that server counts as not answering.
const savedMasterVerdictWaits = 10

// savedMasterTrack is the master lastMaster saves for the replicated targets and the decision a
// start or a reload owes it. Its lock is held for a few assignments only, never across a call: the
// discovery writes it under the cluster lock, the config-sync gate reads it without it, a bootstrap
// or an unprovision clears it.
type savedMasterTrack struct {
	mu sync.Mutex
	// url is the record: the last master armed, kept while the cluster has none until a deliberate
	// action clears it; "" when there is none
	url string
	// replicated: the target's master is the server its replicas replicate from (keepsSavedMaster):
	// lastMaster is url; for the other targets it stays lastmaster (Galera's last node seen)
	replicated bool
	// pending: a start or a reload forgot the master, the record is to be re-declared or dropped
	pending bool
	// legacy: the state was saved by a release that did not keep lastMaster on the master (4.0.1 and
	// before, no lastMaster key): the first decision arms the server answering alone
	legacy bool
	// waitLogged: the saved master not answering was logged for this decision
	waitLogged bool
	// verdictWaits: the passes this decision waited for servers not read yet (savedMasterVerdictWaits)
	verdictWaits int
	// upgradeAtReload: the next reload decides as the first start after an upgrade
	// (ForgetSavedMasterAsUpgrade)
	upgradeAtReload bool
	// forgetAtReload: the next reload starts with no saved master, as a cluster that never had one
	// (ForgetSavedMaster)
	forgetAtReload bool
	// frozen: the record is not updated until the next reload (FreezeSavedMaster): a regression test
	// changes the master as if replication-manager were stopped meanwhile
	frozen bool
	// notice is the state of the last decision, held (CINF0044, CINF0045, WARN0389, ERR00146): written
	// by the discovery, cleared by a deliberate action; atomic, outside mu
	notice atomic.Pointer[savedMasterNotice]
}

func (t *savedMasterTrack) get() (url string, pending, legacy bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.url, t.pending, t.legacy
}

// start: the record read from clusterstate.json at a start; legacy when the state names none
// because its release kept none.
func (t *savedMasterTrack) start(url string, replicated, legacy bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.url, t.replicated, t.pending, t.legacy, t.waitLogged, t.verdictWaits = url, replicated, url != "", legacy, false, 0
}

// reload: a reload forgot the master; the record in memory, never older than the file, is owed its
// decision again. After ForgetSavedMaster, the reload decides as the first start after an upgrade.
func (t *savedMasterTrack) reload(replicated bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.upgradeAtReload {
		t.url, t.legacy, t.upgradeAtReload = "", true, false
	}
	if t.forgetAtReload {
		t.url, t.legacy, t.forgetAtReload = "", false, false
	}
	t.replicated = replicated
	t.pending, t.waitLogged, t.frozen, t.verdictWaits = t.url != "" && replicated, false, false, 0
	if !replicated {
		t.legacy = false
	}
}

// record saves url as the cluster's master and settles the decision; true when the record changed.
func (t *savedMasterTrack) record(url string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	changed := t.url != url
	t.url, t.pending, t.legacy = url, false, false
	return changed
}

// settle: the decision is taken, the record kept.
func (t *savedMasterTrack) settle() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pending, t.legacy = false, false
}

// clear forgets the record and the decision; true when there was something to forget.
func (t *savedMasterTrack) clear() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	had := t.url != "" || t.pending || t.legacy
	t.url, t.pending, t.legacy = "", false, false
	return had
}

// setReplicated follows the target, checked at every pass (a target changed at run time).
func (t *savedMasterTrack) setReplicated(replicated bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.replicated = replicated
}

// saved is what lastMaster saves for a replicated target (ok false for another target).
func (t *savedMasterTrack) saved() (url string, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.url, t.replicated
}

// waitVerdicts counts one more pass waited for servers not read yet; false once
// savedMasterVerdictWaits passes were waited (the decision goes on without them).
func (t *savedMasterTrack) waitVerdicts() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.verdictWaits >= savedMasterVerdictWaits {
		return false
	}
	t.verdictWaits++
	return true
}

// logWait says whether the saved master not answering is to be logged: once per decision.
func (t *savedMasterTrack) logWait() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	first := !t.waitLogged
	t.waitLogged = true
	return first
}

func (t *savedMasterTrack) upgradeNextReload() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.upgradeAtReload, t.forgetAtReload = true, false
}

func (t *savedMasterTrack) forgetNextReload() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.forgetAtReload, t.upgradeAtReload = true, false
}

func (t *savedMasterTrack) freeze() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.frozen = true
}

func (t *savedMasterTrack) isFrozen() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.frozen
}

// savedMasterNotice is the state the last decision on the saved master raised, raised again at every
// pass until it is over: savedMasterNoticeHold after a re-declaration, an upgrade's first master or
// a drop; while the decision is owed for a contested saved master (until zero). A cluster state: the
// decision is the cluster's master, the server is named in the text.
type savedMasterNotice struct {
	key   string
	state state.State
	until time.Time
}

// keepsSavedMaster: the targets whose master is the server its replicas replicate from (master-slave,
// ColumnStore, a relay tier, a binlog server, PostgreSQL streaming and logical). Not active-passive
// (armed by rule), Galera and group replication (their members elect; Galera keeps lastMaster for its
// last node seen), nor the multi-master pair and ring, where every server replicates from another
// (their first read-write server is master). The effective target: a legacy flag counts.
func (cluster *Cluster) keepsSavedMaster() bool {
	switch cluster.GetTopologyTarget() {
	case config.TopoMasterSlave, config.TopoColumnstore, config.TopoMultiTierSlave, config.TopoBinlogServer,
		config.TopoMasterSlavePgStream, config.TopoMasterSlavePgLog:
		return true
	}
	return false
}

// savedMasterAtStart takes the saved master from the state a start reads (GetPersistentState):
// lastMaster, when the target keeps a saved master. The key always written since this change, its
// absence is a state saved by 4.0.1 or before, whose lastMaster named the master seen when the whole
// cluster went down, if it ever did (legacy: the upgrade decision). No state at all is a new cluster,
// or a working directory lost: nothing to re-declare, the proof rule alone. A reload keeps the record
// in memory, which the file may lag by a config-sync cycle.
func (cluster *Cluster) savedMasterAtStart(clsave *ClusterState, lastMasterSaved bool) {
	replicated := cluster.keepsSavedMaster()
	if cluster.initiated {
		cluster.savedMaster.reload(replicated)
		return
	}
	switch {
	case !replicated || clsave == nil:
		cluster.savedMaster.start("", replicated, false)
	case !lastMasterSaved:
		cluster.savedMaster.start("", replicated, true)
		cluster.LogModulePrintf(true, config.ConstLogModTopology, config.LvlInfo,
			"No saved master: the state was saved by a release that did not keep it; the first discovery arms the server answering alone, not a replica")
	default:
		cluster.savedMaster.start(clsave.LastMaster, replicated, false)
		if clsave.LastMaster != "" {
			cluster.LogModulePrintf(true, config.ConstLogModTopology, config.LvlInfo,
				"Saved master %s: re-declared by the first discovery unless the topology changed meanwhile", clsave.LastMaster)
		}
	}
}

// lastMasterToSave is the lastMaster stateToSave writes: the saved master for a replicated target,
// lastmaster (the node seen last when the cluster went down, Galera) for another.
func (cluster *Cluster) lastMasterToSave() string {
	if url, ok := cluster.savedMaster.saved(); ok {
		return url
	}
	if lm := cluster.lastmaster; lm != nil {
		return lm.URL
	}
	return ""
}

// GetSavedMaster is the master the cluster's state saves (lastMaster of clusterstate.json) for a
// replicated target, "" when none.
func (cluster *Cluster) GetSavedMaster() string {
	url, _ := cluster.savedMaster.saved()
	return url
}

// restoreSavedMaster settles, at the discovery of a start or a reload and before any other arming,
// the master the saved state names. It decides once every server's check reached a verdict, read or
// failed (the first check of a new monitor reads nothing; at most savedMasterVerdictWaits passes, then
// a server without one counts as not answering), never on the isolated minority (it has no authority
// to arm), and only for the targets keepsSavedMaster lists.
// The saved master:
//   - is no longer a server of the cluster, replicates from a server, or a replica answering does not
//     replicate from it: dropped (WARN0389), the replicas decide;
//   - does not answer: kept to be decided once it answers, unless the replicas prove another master
//     meanwhile (trackSavedMaster drops it then);
//   - every replica answering replicates from it: armed, proven by them;
//   - no replica answers: re-declared (CINF0044), unless a server answering, not a replica, is
//     read-write and ahead of it (another server promoted while replication-manager was stopped?):
//     then no master and ERR00146 until the operator decides (bootstrap, or one of them made a
//     replica of the other or read-only).
//
// A state saved by a release that kept no saved master gets one decision instead: the server
// answering alone, not a replica, is armed (armLoneServerAfterUpgrade).
func (cluster *Cluster) restoreSavedMaster() {
	saved, pending, legacy := cluster.savedMaster.get()
	if !pending && !legacy {
		return
	}
	if !cluster.keepsSavedMaster() {
		// the target elects or designates its master by its own rule: nothing to decide
		cluster.savedMaster.settle()
		return
	}
	if cluster.GetMaster() != nil {
		return // armed meanwhile: trackSavedMaster settles the decision at the end of the pass
	}
	if cluster.IsFailedArbitrator {
		return
	}
	if cluster.serverVerdictsPending() && cluster.savedMaster.waitVerdicts() {
		return // a server not read yet: what it shows is not known, decided at a later pass
	}
	if legacy {
		cluster.armLoneServerAfterUpgrade()
		return
	}
	var s *ServerMonitor
	for _, sv := range cluster.Servers {
		if sv != nil && sv.URL == saved {
			s = sv
			break
		}
	}
	if s == nil {
		cluster.dropSavedMaster(saved, "it is no longer a server of the cluster")
		return
	}
	if !s.answeredLastCheck() {
		if cluster.savedMaster.logWait() {
			cluster.LogModulePrintf(true, config.ConstLogModTopology, config.LvlInfo,
				"Saved master %s does not answer: it is re-declared once it answers, unless the replicas prove another master meanwhile", s.URL)
		}
		return
	}
	replicas := cluster.answeringReplicas(s)
	if why := cluster.savedMasterChanged(s, replicas); why != "" {
		cluster.dropSavedMaster(saved, why)
		return
	}
	if len(replicas) > 0 {
		cluster.armSavedMaster(s)
		cluster.LogModulePrintf(true, config.ConstLogModTopology, config.LvlInfo,
			"Saved master %s set master again: every replica answering (%d) replicates from it", s.URL, len(replicas))
		return
	}
	if why := cluster.savedMasterContender(s); why != "" {
		desc := fmt.Sprintf(clusterError["ERR00146"], s.URL, why)
		if n := cluster.savedMaster.notice.Load(); n == nil || n.key != "ERR00146" || n.state.ErrDesc != desc {
			cluster.LogModulePrintf(true, config.ConstLogModTopology, config.LvlErr, "%s", desc)
		}
		cluster.savedMaster.notice.Store(&savedMasterNotice{key: "ERR00146", state: state.State{ErrType: "ERROR", ErrDesc: desc, ErrFrom: "TOPO"}})
		return
	}
	others, answering := 0, 0
	for _, sv := range cluster.Servers {
		if sv != nil && sv != s && !sv.IsIgnored() {
			others++
			if sv.answeredLastCheck() {
				answering++
			}
		}
	}
	cluster.armSavedMaster(s)
	desc := fmt.Sprintf(clusterError["CINF0044"], s.URL, answering, others)
	cluster.LogModulePrintf(true, config.ConstLogModTopology, config.LvlInfo, "%s", desc)
	cluster.savedMaster.notice.Store(&savedMasterNotice{key: "CINF0044", state: state.State{ErrType: config.LvlInfo, ErrDesc: desc, ErrFrom: "TOPO"},
		until: time.Now().Add(savedMasterNoticeHold)})
}

// serverVerdictsPending: a server's check has no verdict yet (a new monitor), or one is running.
func (cluster *Cluster) serverVerdictsPending() bool {
	for _, sv := range cluster.Servers {
		if sv != nil && sv.checkVerdictPending() {
			return true
		}
	}
	return false
}

// armSavedMaster arms s, the saved master, and settles the decision (trackSavedMaster keeps the record
// on it). Opened to writes as any master armed by the discovery: by the active monitor at the next pass.
func (cluster *Cluster) armSavedMaster(s *ServerMonitor) {
	cluster.master = s
	cluster.master.SetMaster()
	cluster.savedMaster.settle()
}

// dropSavedMaster forgets the saved master for what shows it changed (WARN0389): the replicas decide.
func (cluster *Cluster) dropSavedMaster(saved, why string) {
	cluster.savedMaster.clear()
	cluster.Save() // lastMaster emptied at the next config-sync cycle (T25)
	desc := fmt.Sprintf(clusterError["WARN0389"], saved, why)
	cluster.LogModulePrintf(true, config.ConstLogModTopology, config.LvlWarn, "%s", desc)
	cluster.savedMaster.notice.Store(&savedMasterNotice{key: "WARN0389", state: state.State{ErrType: "WARNING", ErrDesc: desc, ErrFrom: "TOPO"},
		until: time.Now().Add(savedMasterNoticeHold)})
}

// answeringReplicas are the servers answering, other than s, that replicate on the cluster's channel:
// the replicas whose status this pass read. A server not answering shows nothing of now.
func (cluster *Cluster) answeringReplicas(s *ServerMonitor) []*ServerMonitor {
	var replicas []*ServerMonitor
	for _, sv := range cluster.Servers {
		if sv != nil && sv != s && !sv.IsFailed() && sv.IsSlave && sv.answeredLastCheck() {
			replicas = append(replicas, sv)
		}
	}
	return replicas
}

// savedMasterChanged says what shows that the master changed since s was saved as master, "" when
// nothing does: s replicating from a server, or a replica answering that does not replicate from s,
// directly or through another replica (another server proven master, a replica from elsewhere).
func (cluster *Cluster) savedMasterChanged(s *ServerMonitor, replicas []*ServerMonitor) string {
	if s.IsSlave {
		return fmt.Sprintf("it replicates from %s", cluster.replicaSourceText(s))
	}
	if len(replicas) == 0 {
		return ""
	}
	root := cluster.masterFromReplicaList(replicas)
	if root == s {
		return ""
	}
	if root != nil {
		return fmt.Sprintf("every replica answering replicates from %s", root.URL)
	}
	links := make([]string, 0, len(replicas))
	for _, r := range replicas {
		links = append(links, r.URL+" from "+cluster.replicaSourceText(r))
	}
	return "the replicas answering do not all replicate from it: " + strings.Join(links, ", ")
}

// replicaSourceText names the source of replica r on the cluster's channel: the server of the cluster
// it replicates from, else its source host and port as written.
func (cluster *Cluster) replicaSourceText(r *ServerMonitor) string {
	if src := cluster.replicaSource(r); src != nil {
		return src.URL
	}
	if ss, err := r.GetSlaveStatus(r.ReplicationSourceName); err == nil && ss != nil && ss.MasterHost.String != "" {
		return ss.MasterHost.String + ":" + ss.MasterPort.String + " (not a server of the cluster)"
	}
	return "an unknown source"
}

// savedMasterContender says which server answering may have been promoted while replication-manager
// was stopped, "" when none: not a replica, read-write, and ahead of the saved master s (it holds
// transactions s does not).
func (cluster *Cluster) savedMasterContender(s *ServerMonitor) string {
	for _, x := range cluster.Servers {
		if x == nil || x == s || x.IsIgnored() || x.IsSlave || x.HaveReadOnly || !x.answeredLastCheck() {
			continue
		}
		if ahead, why := serverAheadOf(x, s); ahead {
			return fmt.Sprintf("%s answers read-write, replicates from no server and is ahead of it (%s)", x.URL, why)
		}
	}
	return ""
}

// serverAheadOf says whether x holds transactions s does not, from the GTID positions their checks read
// (CurrentGtid): MySQL and Percona 5.7+ identity by identity (gtidFirstAhead: a UUID and each of its
// tags), MariaDB domain by domain (gtidNotAheadOf: the sequence of each domain). An empty position holds
// nothing s lacks when the server writes GTIDs (binary log on, MySQL gtid_mode on). What cannot be
// compared counts as ahead, the operator decides: PostgreSQL (no GTID; two primaries), a server without
// binary log or GTID, two flavors.
func serverAheadOf(x, s *ServerMonitor) (bool, string) {
	if x.IsPostgreSQLHost() || s.IsPostgreSQLHost() {
		return true, "a PostgreSQL primary: its WAL position is not compared with the saved master's"
	}
	if x.DBVersion == nil || s.DBVersion == nil {
		return true, "its version is not read: positions not compared"
	}
	if !x.HaveBinlog {
		return true, "binary log off: its writes have no GTID to compare"
	}
	if x.DBVersion.IsMySQLOrPercona() && !x.HaveMySQLGTID {
		return true, "gtid_mode off: its writes have no GTID to compare"
	}
	xs, ss := gtid.SprintOf(x.CurrentGtid), gtid.SprintOf(s.CurrentGtid)
	if xs == "" {
		return false, ""
	}
	what := fmt.Sprintf("GTID %s, the saved master %s", xs, ss)
	if ss == "" {
		what = fmt.Sprintf("GTID %s, the saved master none", xs)
	}
	switch {
	case x.hasGtidIdentity() && s.hasGtidIdentity():
		var recorded gtid.List
		if s.CurrentGtid != nil {
			recorded = *s.CurrentGtid
		}
		seen := map[uint64]bool{}
		for _, g := range *x.CurrentGtid {
			if seen[g.ServerID] {
				continue
			}
			seen[g.ServerID] = true
			if _, _, _, found := gtidFirstAhead(*x.CurrentGtid, recorded, g.ServerID); found {
				return true, what
			}
		}
		return false, ""
	case x.DBVersion.IsMariaDB() && s.DBVersion.IsMariaDB():
		if !gtidNotAheadOf(xs, ss) {
			return true, what
		}
		return false, ""
	}
	return true, "positions of two flavors or a MySQL before 5.7 not compared"
}

// armLoneServerAfterUpgrade is the decision of the first start after an upgrade from a release that kept
// no saved master (4.0.1 and before): the cluster ran with a master the state does not name. This
// decision, and this one only, arms the server answering alone, not a replica, no replica answering:
// what the discovery of those releases armed (from its binlog dump threads; replicas down cannot prove
// it). Any other case is left to the replicas' proof. trackSavedMaster saves the master armed, and the
// state saved from then on names the master: the next start re-declares or drops it.
func (cluster *Cluster) armLoneServerAfterUpgrade() {
	cluster.savedMaster.settle()
	var lone *ServerMonitor
	quiet := 0
	for _, sv := range cluster.Servers {
		if sv == nil || sv.IsIgnored() {
			continue
		}
		if !sv.answeredLastCheck() {
			quiet++
			continue
		}
		if sv.IsSlave {
			cluster.LogModulePrintf(true, config.ConstLogModTopology, config.LvlInfo,
				"First start after an upgrade, no saved master: %s is a replica, the replicas decide the master", sv.URL)
			return
		}
		if lone != nil {
			cluster.LogModulePrintf(true, config.ConstLogModTopology, config.LvlInfo,
				"First start after an upgrade, no saved master: %s and %s answer, neither a replica: no master without proof", lone.URL, sv.URL)
			return
		}
		lone = sv
	}
	if lone == nil {
		cluster.LogModulePrintf(true, config.ConstLogModTopology, config.LvlInfo,
			"First start after an upgrade, no saved master: no server answers, the replicas decide the master")
		return
	}
	cluster.master = lone
	cluster.master.SetMaster()
	desc := fmt.Sprintf(clusterError["CINF0045"], lone.URL, quiet)
	cluster.LogModulePrintf(true, config.ConstLogModTopology, config.LvlInfo, "%s", desc)
	cluster.savedMaster.notice.Store(&savedMasterNotice{key: "CINF0045", state: state.State{ErrType: config.LvlInfo, ErrDesc: desc, ErrFrom: "TOPO"},
		until: time.Now().Add(savedMasterNoticeHold)})
}

// trackSavedMaster keeps lastMaster on the master the discovery ends with: a new one goes into
// clusterstate.json at the next config-sync cycle (cluster.Save, T25). A master lost is not saved: the
// record is the last master until a deliberate action clears it. A decision still owed at a start is
// settled by the master armed meanwhile: the saved one, proven, or another, and the saved one is dropped
// (WARN0389). The in-memory lastmaster keeps its own meaning (the master seen when the whole cluster went
// down, which the rejoin re-crowns): it is not moved here.
func (cluster *Cluster) trackSavedMaster() {
	replicated := cluster.keepsSavedMaster()
	cluster.savedMaster.setReplicated(replicated)
	m := cluster.master
	if m == nil || !replicated || cluster.savedMaster.isFrozen() {
		return
	}
	saved, pending, _ := cluster.savedMaster.get()
	if pending && saved != "" && saved != m.URL {
		cluster.dropSavedMaster(saved, fmt.Sprintf("%s is master, proven by the replicas", m.URL))
	}
	if cluster.savedMaster.record(m.URL) {
		cluster.Save()
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo,
			"Master %s saved: re-declared after a restart of replication-manager unless the topology changed meanwhile", m.URL)
	}
}

// clearSavedMaster forgets the saved master for a deliberate action that leaves the cluster without one
// (a replication bootstrap or its cleanup, the unprovision of the cluster): a restart has nothing to
// re-declare.
func (cluster *Cluster) clearSavedMaster(why string) {
	cluster.savedMaster.notice.Store(nil)
	if cluster.savedMaster.clear() {
		cluster.Save()
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "Saved master forgotten: %s", why)
	}
}

// raiseSavedMasterNotice raises the state of the last decision on the saved master again while it holds.
func (cluster *Cluster) raiseSavedMasterNotice() {
	n := cluster.savedMaster.notice.Load()
	if n == nil {
		return
	}
	over := !n.until.IsZero() && time.Now().After(n.until)
	if n.until.IsZero() {
		// contested: while the decision is owed, and no master is armed meanwhile
		_, pending, _ := cluster.savedMaster.get()
		over = !pending || cluster.GetMaster() != nil
	}
	if over {
		cluster.savedMaster.notice.CompareAndSwap(n, nil)
		return
	}
	cluster.SetState(n.key, n.state)
}
