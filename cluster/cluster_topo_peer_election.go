// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/signal18/replication-manager/config"
)

// The master the arbitration peer elected, for a monitor that knows no master (#2538).
//
// An active/passive pair: the active stops with its master, the standby alone wins the arbitration and
// fails over to the replica, the old active starts again while its old master is still down. Both standby
// after the restart, the main instance takes Active back (HeartbeatPeerSplitBrain, in calm). Its fresh
// discovery found no master: the promotion ended the elected server's link, so it is no replica, and its
// only replica, the old master, is down, so no replica proves it (the discovery infers the master from the
// replicas only). The winner of a
// split brain is relearned from the peer when the split ends (ArbitratorHandler, fetchMasterFromPeer),
// but a restarted instance never saw the split, and that fetch only kept the crash for the old master's
// rejoin: the cluster stayed without a master (ERR00012, ERR00021) until the old master came back. So an
// active that knows no master asks its peer for its last election (askPeerElection), and the discovery
// takes the elected master when what the servers show agrees (setMasterFromPeerElection). The ask only
// reads: the peer's crash is kept here, for the old master's rejoin, once the servers agree, never before
// (a stale election kept here would pin a live master Failed and rejoin it under the peer's choice).

// peerElectionAskInterval is how often a monitor that knows no master asks its arbitration peer for its
// last election, the first time at its first pass in calm without a master.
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

// askPeerElection asks the arbitration peer for its last election while this monitor is active and knows
// no master, out of a split brain and not the minority, at most every peerElectionAskInterval, one ask at a
// time and in the background (readPeerElection): the monitoring tick never waits for the peer's API.
// Called by ArbitratorHandler in calm.
func (cluster *Cluster) askPeerElection() {
	if !cluster.Conf.Arbitration || !cluster.IsActive() || cluster.GetMaster() != nil || cluster.IsSplitBrain || cluster.IsFailedArbitrator ||
		cluster.Conf.ArbitrationPeerHosts == "" || !cluster.IsTopologyTargetMasterSlave(cluster.Conf.TopologyTarget) {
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
		"Server %s was set master: the arbitration peer elected it in place of %s, it answers, replicates from no server, and no other server answers", m.URL, pe.crash.URL)
	cluster.materializePeerCrash(pe.crash)
	cluster.master = m
	cluster.master.SetMaster()
	return true
}

// masterFromPeerElection is the server the arbitration peer elected in its last failover or switchover,
// for the discovery of a monitor that knows no master and to which no replica proves one
// (setMasterFromPeerElection, after the inference from the replicas). nil unless what the servers show
// agrees:
//   - this monitor is active (it drives the cluster: a standby keeps the master it knows), out of a split
//     brain and not the minority, on a target whose replicas prove the master (master-slave, columnstore);
//   - no replica answers: the replicas prove the master, the peer's word never overrules them;
//   - the peer's answer is recent (peerElectionMaxAge), the peer still monitors the master it elected
//     (its election is not history there), and the election is no older than any master change this
//     replication-manager recorded itself (its failover history): a later failover or switchover of its
//     own outdates the peer's election;
//   - the elected server is a server of the cluster, not ignored, answered its last check and replicates
//     from no server;
//   - no other server answered its last check: another server answering could be a writable master too
//     (the old master back on its own), and the peer's word does not tell them apart. When the old master
//     comes back, its rejoin takes the peer's crash and settles it (RejoinMaster); any other case is the
//     operator's.
//
// It designates only: nothing is written on a server (the active opens its master at the next pass, as it
// does for any master it keeps; a standby never does) and no replication link changes (T27).
// The election it took is returned with the server, for the log.
func (cluster *Cluster) masterFromPeerElection() (*ServerMonitor, *peerElection) {
	if cluster.master != nil || !cluster.Conf.Arbitration || !cluster.IsActive() || cluster.IsSplitBrain || cluster.IsFailedArbitrator ||
		!cluster.IsTopologyTargetMasterSlave(cluster.Conf.TopologyTarget) || len(cluster.slaves) > 0 {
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
	for _, s := range cluster.Servers {
		if s != nil && s != m && s.answeredLastCheck() {
			return nil, s.URL + " answers too"
		}
	}
	return m, ""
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
