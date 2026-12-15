// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// The master the arbitration peer elected, for a monitor that knows no master (#2538).
//
// An active/passive pair: the active stops with its master, the standby alone wins the arbitration and
// fails over to the replica, the old active starts again while its old master is still down. Both standby
// after the restart, the main instance takes Active back (HeartbeatPeerSplitBrain, in calm). Its fresh
// discovery found no master: the promotion ended the elected server's link, so it is no replica, and its
// only replica, the old master, is down, so no replica proves it (masterFromReplicas). The winner of a
// split brain is relearned from the peer when the split ends (ArbitratorHandler, fetchMasterFromPeer),
// but a restarted instance never saw the split, and that fetch only kept the crash for the old master's
// rejoin: the cluster stayed without a master (ERR00012, ERR00021) until the old master came back. So a
// monitor that knows no master asks its peer for its last election (askPeerElection), and the active's discovery
// takes the elected master when what the servers show agrees (setMasterFromPeerElection). The ask only
// reads: the peer's crash is kept here, for the old master's rejoin, once the servers agree, never before
// (a stale election kept here would pin a live master Failed and rejoin it under the peer's choice).

// peerElectionAskInterval is how often a monitor that knows no master asks its arbitration peer for its
// last election, the first time at its first pass (askPeerElection).
const peerElectionAskInterval = 30 * time.Second

// peerElectionMaxAge is the age past which an answer of the peer is no longer taken: the discovery
// decides from the answer of the last asks, never from an older one.
const peerElectionMaxAge = 2 * peerElectionAskInterval

// peerElection is the last election the arbitration peer answered (readPeerElection): the crash of its
// last failover or switchover (the master it replaced, URL, the master it elected, ElectedMasterURL, when,
// UnixTimestamp), the master the peer monitors now ("" when it knows none) and when this monitor read them.
type peerElection struct {
	crash      *Crash
	peerMaster string
	fetched    time.Time
}

// askPeerElection asks the arbitration peer for its last election while this monitor knows no master, out of
// a split brain and not the minority, at most every peerElectionAskInterval, one ask at a time and in the
// background (readPeerElection): the monitoring tick never waits for the peer's API. Called by the tick after
// each discovery, from the first pass on, a standby included: the ask only reads, and only the active takes
// the election (masterFromPeerElection). A restarted instance is standby at its first pass and active from
// the next one: asked then, the election came one pass after the active's first, and an old master back
// meanwhile answered before it was pinned (#2612).
func (cluster *Cluster) askPeerElection() {
	if !cluster.Conf.Arbitration || cluster.GetMaster() != nil || cluster.IsSplitBrain || cluster.IsFailedArbitrator ||
		cluster.Conf.ArbitrationPeerHosts == "" || !cluster.armsMasterFromReplicas() {
		return
	}
	if time.Since(cluster.peerElectionAskedAt) < peerElectionAskInterval || !cluster.peerElectionAsking.CompareAndSwap(false, true) {
		return
	}
	cluster.peerElectionAskedAt = time.Now()
	cluster.trackTickGoroutine(func() {
		defer cluster.peerElectionAsking.Store(false)
		cluster.readPeerElection()
	})
}

// readPeerElection reads the arbitration peer's last election (peerLastCrash, with its stale guards) and the
// master the peer monitors now, and keeps them for the next discovery: nothing else changes here. A peer
// that does not answer leaves the previous answer, which ages out (peerElectionMaxAge).
func (cluster *Cluster) readPeerElection() {
	s, err := cluster.peerLogin()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModArbitration, config.LvlDbg, "No master known: the arbitration peer's last election could not be read: %s", err)
		return
	}
	last, err := cluster.peerLastCrash(s)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModArbitration, config.LvlDbg, "No master known: the arbitration peer's last election could not be read: %s", err)
		return
	}
	if last == nil {
		cluster.peerElection.Store(nil)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModArbitration, config.LvlDbg, "No master known: the arbitration peer has no election to give")
		return
	}
	current, err := cluster.peerCurrentMaster(s)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModArbitration, config.LvlDbg, "No master known: the master the arbitration peer monitors could not be read: %s", err)
		return
	}
	cluster.peerElection.Store(&peerElection{crash: last, peerMaster: current, fetched: time.Now()})
}

// peerCurrentMaster is the master the arbitration peer monitors now (its topology/master), "" when it
// knows none.
func (cluster *Cluster) peerCurrentMaster(s *peerSession) (string, error) {
	body, err := s.get("/api/clusters/" + cluster.Name + "/topology/master")
	if err != nil {
		return "", err
	}
	var m *struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(body, &m); err != nil {
		return "", fmt.Errorf("peer topology/master parse: %w", err)
	}
	if m == nil {
		return "", nil
	}
	return m.URL, nil
}

// setMasterFromPeerElection sets the master the arbitration peer elected (masterFromPeerElection), and
// keeps the peer's crash here (materializePeerCrash) for the old master's rejoin when it comes back, as at
// the end of a split. Called by TopologyDiscover, under the cluster lock, after the inference from the
// replicas; true when it set one.
func (cluster *Cluster) setMasterFromPeerElection() bool {
	m, pe := cluster.masterFromPeerElection()
	if m == nil {
		return false
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo,
		"Server %s was set master: the arbitration peer elected it in place of %s, it answers, replicates from no server, and no other server answers (the old master started again since the election excepted)", m.URL, pe.crash.URL)
	cluster.materializePeerCrash(pe.crash)
	cluster.master = m
	cluster.master.SetMaster()
	return true
}

// masterFromPeerElection is the server the arbitration peer elected in its last failover or switchover,
// for the discovery of a monitor that knows no master and to which no replica proves one
// (setMasterFromPeerElection, after masterFromReplicas). nil unless what the servers show agrees:
//   - this monitor is active (it drives the cluster: a standby keeps the master it knows), out of a split
//     brain and not the minority, on a target whose replicas prove the master (armsMasterFromReplicas),
//     every server's check of the pass done;
//   - no replica answers: the replicas prove the master, the peer's word never overrules them;
//   - the peer's answer is recent (peerElectionMaxAge), the peer still monitors the master it elected
//     (its election is not history there), and the election is no older than any master change this
//     replication-manager recorded itself (its failover history): a later failover or switchover of its
//     own outdates the peer's election;
//   - the elected server is a server of the cluster, not ignored, answered its last check and replicates
//     from no server;
//   - no other server answered its last check: another server answering could be a writable master too,
//     and the peer's word does not tell them apart. The one exception is the old master the election
//     replaced, started again since it (oldMasterBackSince): pinned Failed with the election, it is
//     fenced read-only and rejoined under the elected master by the active (#2612). Whenever the old
//     master comes back, its rejoin takes the peer's crash and settles it (RejoinMaster); any other case is
//     the operator's.
//
// It designates only: nothing is written on a server (the active opens its master at the next pass, as it
// does for any master it keeps; a standby never does) and no replication link changes (T27).
// The election it took is returned with the server, for the log.
func (cluster *Cluster) masterFromPeerElection() (*ServerMonitor, *peerElection) {
	if cluster.master != nil || !cluster.Conf.Arbitration || !cluster.IsActive() || cluster.IsSplitBrain || cluster.IsFailedArbitrator ||
		!cluster.armsMasterFromReplicas() || len(cluster.slaves) > 0 || cluster.serverCheckInFlight() {
		return nil, nil
	}
	pe := cluster.peerElection.Load()
	if pe == nil || pe.crash == nil || pe.crash.ElectedMasterURL == "" || time.Since(pe.fetched) > peerElectionMaxAge {
		return nil, nil
	}
	m, refused := cluster.checkPeerElection(pe)
	if refused != "" {
		cluster.hintPeerElection(pe, refused)
		return nil, nil
	}
	cluster.peerElectionHint = ""
	return m, pe
}

// checkPeerElection is the elected server when what the servers show agrees with the peer's election,
// else why not (masterFromPeerElection).
func (cluster *Cluster) checkPeerElection(pe *peerElection) (*ServerMonitor, string) {
	if pe.peerMaster != pe.crash.ElectedMasterURL {
		now := pe.peerMaster
		if now == "" {
			now = "none"
		}
		return nil, "the peer monitors another master now (" + now + ")"
	}
	for _, cr := range cluster.FailoverHistory {
		if cr != nil && cr.UnixTimestamp > pe.crash.UnixTimestamp {
			return nil, fmt.Sprintf("this replication-manager recorded a later master change (%s elected at %s)", cr.ElectedMasterURL, time.Unix(cr.UnixTimestamp, 0).UTC().Format(time.RFC3339))
		}
	}
	m := cluster.GetServerFromURL(pe.crash.ElectedMasterURL)
	switch {
	case m == nil:
		return nil, "it is not a server of the cluster"
	case m.IsIgnored():
		return nil, "it is ignored"
	case !m.answeredLastCheck():
		return nil, "it does not answer"
	case m.IsSlave:
		return nil, "it replicates from a server"
	}
	now := time.Now()
	margin := oldMasterBackMargin(cluster.Conf.MonitoringTicker)
	for _, s := range cluster.Servers {
		if s != nil && s != m && s.answeredLastCheck() {
			if oldMasterBackSince(s, pe.crash, now, margin) {
				// the server the peer replaced, started again since the election: the designation pins
				// it Failed, the active fences it read-only and rejoins it (#2612)
				continue
			}
			return nil, s.URL + " answers too"
		}
	}
	return m, ""
}

// oldMasterBackSince: s is the old master the peer's election replaced (crash.URL), it replicates from no
// server, and its database started after that election by more than margin (its uptime is shorter than the
// election's age): the old master back after its failover (#2612). The elected master is taken all the same
// and the old master is pinned Failed with it (materializePeerCrash), so the active fences it read-only and
// rejoins it under the elected master, the rejoin applying its own divergence rules (the crash's GTID position,
// a flashback or a reseed when configured, else the server left in error with its states; never a replay). A
// server that ran through the election (an old master cut off that may have taken writes) or whose uptime is
// unknown is not: two possible masters, the operator's case, as before.
//
// IsSlave and the uptime are those of the check the caller found answered (answeredLastCheck): this pass's.
func oldMasterBackSince(s *ServerMonitor, crash *Crash, now time.Time, margin time.Duration) bool {
	if s == nil || crash == nil || s.URL != crash.URL || s.IsSlave {
		return false
	}
	up := s.GetDatabaseUptime()
	return up > 0 && now.Unix()-up > crash.UnixTimestamp+int64(margin/time.Second)
}

// oldMasterBackMargin is how much later than the peer's election a database start must be to be read as after
// it: two monitoring ticks (the uptime was read by the last check, up to a tick earlier, which makes the start
// look later) and 5 s of clock difference between the two monitors (the election's time is the peer's). The
// margin is deliberate: a start close to the election is refused, the safe side.
func oldMasterBackMargin(tickerSeconds int64) time.Duration {
	if tickerSeconds < 1 {
		tickerSeconds = 1
	}
	return time.Duration(2*tickerSeconds)*time.Second + 5*time.Second
}

// hintPeerElection logs why the peer's election is not taken, once per change.
func (cluster *Cluster) hintPeerElection(pe *peerElection, refused string) {
	hint := pe.crash.ElectedMasterURL + ": " + refused
	if cluster.peerElectionHint == hint {
		return
	}
	cluster.peerElectionHint = hint
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo,
		"No master known: the arbitration peer elected %s in place of %s, not set master: %s", pe.crash.ElectedMasterURL, pe.crash.URL, refused)
}

// assertPeerCrashPins keeps WARN0389 open, per server, for each old master the active pinned on the peer's
// election (pinFailedOnPeerCrash) until its Failed->up edge (consumePeerCrashPin) or until it replicates: the
// server and the action are a state, not only a log line (#2612). A pinned server made master since (a
// switchover) is no old master any more, and a monitor that is no longer active drives nothing: both drop the pin.
func (cluster *Cluster) assertPeerCrashPins() {
	for _, s := range cluster.Servers {
		if s == nil || !s.peerCrashPin.Load() {
			continue
		}
		if s.IsMaster() || !cluster.IsActive() {
			s.peerCrashPin.Store(false)
			continue
		}
		elected := "the elected master"
		if cr := cluster.getCrashFromJoiner(s.URL); cr != nil && cr.ElectedMasterURL != "" {
			elected = cr.ElectedMasterURL
		}
		then := "rejoined under the elected master"
		if !cluster.Conf.Autorejoin {
			then = "left for the operator to rejoin (autorejoin is off)"
		}
		cluster.SetState("WARN0389", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["WARN0389"], s.URL, elected, then), ErrFrom: "TOPO", ServerUrl: s.URL})
	}
}
