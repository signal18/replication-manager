// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//
//	Stephane Varoqui  <svaroqui@gmail.com>
//
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.
package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/gtid"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/state"
)

func (server *ServerMonitor) RejoinLoop() error {
	cluster := server.ClusterGroup
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "rejoin %s to the loop", server.URL)
	child := server.GetSibling()
	if child == nil {
		return errors.New("Could not found sibling slave")
	}
	child.ReplicationLink().Stop(LinkByRejoin)
	child.SetReplicationGTIDSlavePosFromServer(server, LinkByRejoin)
	child.ReplicationLink().Start(LinkByRejoin)
	return nil
}

// rejoinHeldByBootstrap says whether an automatic rejoin waits for a bootstrap replication
// in progress, which sets up every server itself (#2174); the skip is logged in debug.
func (cluster *Cluster) rejoinHeldByBootstrap(server *ServerMonitor, what string) bool {
	if cluster.inBootstrapReplication.Load() == 0 {
		return false
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "%s %s skipped: bootstrap replication in progress", what, server.URL)
	return true
}

// rejoinMaster a server that just show up without slave status: the native link's Rejoin
// (replication_native.go), what every caller goes through.
func (server *ServerMonitor) rejoinMaster() error {
	cluster := server.ClusterGroup
	// Re-entrancy guard so this can be spawned async from EVERY call site (operator,
	// armed, and the auto Failed->up edge) and never block the monitor loop — a
	// logical/physical reseed can run for hours or days. If a rejoin for this server
	// is already running, return immediately rather than starting a duplicate.
	if !server.rejoinInProgress.CompareAndSwap(false, true) {
		return nil
	}
	defer server.rejoinInProgress.Store(false)
	// Check if master exists in topology before rejoining.
	defer func() {
		cluster.rejoinCond.Send <- true
	}()

	if server.IsPostgreSQLHost() {
		// A former PostgreSQL primary rejoins on its data directory (re-seed armed by the
		// jobs sidecar, applied at restart): none of the statements below exists there.
		return server.postgresRejoin()
	}

	if cluster.Conf.ActivePassive {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Rejoining %s ignored caused by active-passive mode", server.URL)
		return nil
	}

	if cluster.GetTopology() == config.TopoMultiMasterWsrep {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Rejoining leader %s ignored caused by wsrep protocol", server.URL)
		return nil
	}

	if cluster.StateMachine.IsInFailover() || cluster.rejoinHeldByBootstrap(server, "rejoin of the master") {
		return nil
	}
	// if cluster.Conf.LogLevel > 2 {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Rejoining standalone server %s", server.URL)
	// }
	// Rejoin must write (change master, start slave, flashback): release any
	// minority read-lock freeze still held on this server. Idempotent.
	server.UnfreezeReadLock()
	// Strange here add comment for why
	cluster.canFlashBack = true

	// A reseed armed by a previous rejoin tick is still in flight: the rejoin is
	// NOT finished — its outcome is recorded by reconcileDeferredRejoinReseeds
	// (from observed health, once IsReseeding clears), not here. Do not re-enter or
	// record; hold the one-shot until completion. reseedFromRejoin covers the tiny
	// window after the reseed clears IsReseeding but before finishRejoin lands.
	if server.HasAnyReseedingState() || server.reseedFromRejoin.Load() {
		return nil
	}

	// ONE-SHOT terminator: this event already ended with a recorded result (in
	// crash history). Do nothing until an explicit re-arm (rearmRejoin) copies it
	// back. Makes the Failed->up edge AND the per-tick topology extra-master call
	// idempotent — this replaces the old age cap / re-fetch loop.
	if cluster.rejoinAlreadyAttempted(server.URL) {
		return nil
	}

	// CURRENT-MASTER GUARD: RejoinMaster fires on every state edge (Failed->up,
	// Maintenance->up, the topology extra-master call) and, with no local crash, asks
	// the peer for a verdict. After a switchover the NEW master takes such an edge; on
	// 2026-09-14 (belair, #1793) the peer answered with a 4-day-old failoverHistory
	// entry naming that master as the LOSER, and repman ran CHANGE MASTER on the live
	// master -- a replication ring, both sides writable. Never re-slave the current
	// master unless a crash NEWER than its promotion names it.
	if cluster.rejoinWouldDemoteMaster(server) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Rejoin of %s skipped: it is the current master and no crash newer than its promotion names it", server.URL)
		return nil
	}

	// Transactions the returning server holds prepared (XA): they keep their locks across its
	// restart and a replication applying the same rows waits on them. Checked before anything
	// re-slaves it; a state while they remain (CheckPreparedXA, #2554).
	server.checkPreparedXA()

	// CRASH SOURCE — the ONLY election-specific step. Local crash first; if none
	// involves this server and arbitration is on, fetch the peer's verdict on
	// demand (a single-repman cluster has no peer and just keeps its local crash).
	var peerFetchErr error
	peerFetchTried := false
	if cluster.Conf.Arbitration && cluster.getCrashFromJoiner(server.URL) == nil && cluster.getCrashFromMaster(server.URL) == nil {
		peerFetchTried = true
		if _, peerFetchErr = cluster.fetchMasterFromPeer(); peerFetchErr != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Rejoin %s: peer verdict unavailable: %s", server.URL, peerFetchErr)
		}
	}

	// ROLE: is this RETURNING server the elected WINNER (a crash names it as
	// ElectedMasterURL and it is not itself a loser)? Then CROWN it, never slave
	// it. The LOSER (that crash's URL) rejoins through its own RejoinMaster call
	// (the topology extra-master path) — on the minority the colocated old master
	// never gets a Failed->up edge of its own.
	if cluster.getCrashFromJoiner(server.URL) == nil {
		if win := cluster.getCrashFromMaster(server.URL); win != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Returning server %s is the peer-elected master — crowning it (loser %s rejoins separately)", server.URL, win.URL)
			cluster.master = server
			server.SetMaster()
			if server.IsReadOnly() && !server.IsRelay {
				server.SetReadWrite()
			}
			cluster.lastmaster = nil
			cluster.backendStateChangeProxies()
			return nil
		}
	}

	// MASTER ADOPTION: the minority nil'd its master pointer; the crash names the
	// winner, so adopt it here and converge with the master!=nil path below.
	if cluster.master == nil {
		if cr := cluster.getCrashFromJoiner(server.URL); cr != nil && cr.ElectedMasterURL != "" {
			if m := cluster.GetServerFromURL(cr.ElectedMasterURL); m != nil {
				cluster.master = m
				m.SetMaster()
			}
		}
	}

	if cluster.master != nil {
		if server.URL != cluster.master.URL {
			cluster.SetState("WARN0022", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0022"], server.URL, cluster.master.URL), ErrFrom: "REJOIN"})
			server.RejoinScript()
			if cluster.Conf.MultiMasterGrouprep {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Group replication rejoin: %s joins the group", server.URL)
				server.GroupReplication().Start(LinkByRejoin)

			} else {
				if cluster.Conf.FailoverSemiSyncState {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Set semisync replica and disable semisync leader %s", server.URL)
					logs, err := server.SetSemiSyncReplica()
					cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed Set semisync replica and disable semisync  %s, %s", server.URL, err)
				}
				crash := cluster.getCrashFromJoiner(server.URL)
				if crash == nil {
					// No divergence record for this server. Preserve the existing
					// conservative behaviour (SST for a known old master, reseed if
					// armed), but every exit now ENDS the cycle via finishRejoin so it
					// is one-shot and its outcome is visible in history.
					cluster.SetState("ERR00066", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(clusterError["ERR00066"], server.URL, cluster.master.URL), ErrFrom: "REJOIN"})
					if cluster.oldMaster != nil && cluster.oldMaster.URL == server.URL {
						err := server.RejoinMasterSST()
						cluster.finishRejoin(server.URL, rejoinResultOf(err))
						return nil
					}
					if cluster.Conf.Autoseed {
						// ReseedMasterSST refuses a node not proven fresh (F1, #1979):
						// recorded as restore-refused (WARN0237), left to an operator reseed.
						err := server.ReseedMasterSST()
						if errors.Is(err, errRestoreRefused) {
							cluster.finishRejoin(server.URL, RejoinResultRestoreRefused)
							return nil
						}
						cluster.recordOrDeferRejoin(server, err)
						return nil
					}
					// PEER-UNREACHABLE (real-world transient split): arbitration is on and
					// we TRIED to fetch the verdict but the peer did not answer. We must
					// NOT blindly re-slave on current GTID — this server may hold a
					// divergent tail we simply could not learn about. Fence it, record a
					// RETRYABLE result (rejoinAlreadyAttempted ignores peer-unreachable),
					// and try again next tick when the peer recovers.
					if cluster.Conf.Arbitration && peerFetchTried && peerFetchErr != nil {
						logs, roErr := server.SetReadOnly()
						cluster.LogSQL(logs, roErr, server.URL, "Rejoin", config.LvlErr, "Failed to fence %s read-only while peer verdict unavailable: %s", server.URL, roErr)
						cluster.finishRejoin(server.URL, RejoinResultPeerUnreached)
						cluster.backendStateChangeProxies()
						return nil
					}
					// No crash, no old-master anchor, no autoseed: attach read-only
					// under the elected master on current GTID (no divergence record to
					// recover). Strict mode still protects if anything is out of order.
					// A failed attach ends the rejoin as failed (WARN0186), never as
					// no-divergence: the server is not replicating (#2226).
					result := RejoinResultNoDivergence
					if err := server.attachAsReadOnlySlave(cluster.master); err != nil {
						result = RejoinResultFailed
					}
					cluster.finishRejoin(server.URL, result)
					cluster.backendStateChangeProxies()
					return nil
				} //crash info is available
				if cluster.Conf.AutorejoinBackupBinlog {
					server.freezeThenCaptureLostEvents(crash)
				}

				// OPERATOR-CHOSEN METHOD (GUI delta viewer): if the re-armed crash
				// carries a method it OVERRIDES the automatic flashback/SST cascade for
				// this one attempt. All methods are runnable on any crash — the delta
				// verdict informs, it does not gate.
				if crash.RejoinMethod != "" {
					server.rejoinWithMethod(crash)
					return nil
				}

				err := server.rejoinMasterIncremental(crash)
				if errors.Is(err, errLostEventsNotSaved) {
					// stopped before RESET MASTER (ERR00141): no reseed, which would overwrite
					// what is not saved, and no attach; what was captured is archived
					server.saveBinlog(crash)
					cluster.finishRejoin(server.URL, RejoinResultFailed)
					cluster.backendStateChangeProxies()
					return nil
				}
				if err != nil {
					// testFailoverRejoinTaggedGtidDivergence (regtest/) reads this line, which must end with the server URL, as the mark of the
					// divergent path of the rejoin: keep its wording.
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Failed to autojoin incremental to master %s", server.URL)
					sstErr := server.RejoinMasterSST()
					if sstErr != nil {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "State transfer rejoin failed")
						// Could not clean the tail. Distinguish WHY for the operator:
						//   diverged + not reversible -> not-flashback-able (manual)
						//   otherwise (incl. empty)   -> no method / generic failure
						// An EMPTY delta is never "not-flashback-able" — nothing diverged.
						result := RejoinResultNoMethod
						if crash.DeltaAnalyzed && crash.Diverged() && !crash.DeltaFlashable {
							result = RejoinResultNotFlashback
						}
						// Persist the captured delta archive (crash-bin dir) BEFORE
						// finishing — the failure path must still leave the binlog delta
						// for the viewer. The old code ran saveBinlog unconditionally; the
						// early return here would otherwise skip it (regression 2026-07-15:
						// 10 trx counted but no delta content in the viewer).
						if cluster.Conf.AutorejoinBackupBinlog {
							server.saveBinlog(crash)
						}
						// ALWAYS end attached read-only under the elected master: strict
						// mode protects a divergent tail as SlaveErr — never a floating
						// writable standalone.
						// its error is logged inside; the result is already a failure
						server.attachAsReadOnlySlave(cluster.master)
						cluster.finishRejoin(server.URL, result)
						cluster.backendStateChangeProxies()
						return nil
					}
				}
				if cluster.Conf.AutorejoinBackupBinlog {
					server.saveBinlog(crash)
				}
				// Success: no-divergence if the delta was empty (clean re-slave),
				// otherwise a real recovery of a diverged tail.
				result := RejoinResultSuccess
				if crash.DeltaAnalyzed && !crash.Diverged() {
					result = RejoinResultNoDivergence
				}
				cluster.finishRejoin(server.URL, result)

			}

			// if consul or internal proxy need to adapt read only route to new slaves
			cluster.backendStateChangeProxies()
		}
	} else {
		//no master discovered rediscovering from last seen
		if cluster.lastmaster != nil {
			if cluster.lastmaster.ServerID == server.ServerID {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Rediscovering same master from last seen master: %s", server.URL)
				cluster.master = server
				server.SetMaster()
				server.SetReadWrite()
				cluster.lastmaster = nil
			} else {
				if !cluster.Conf.FailRestartUnsafe {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Rediscovering not the master from last seen master: %s", server.URL)
					server.rejoinMasterAsSlave()
					// if consul or internal proxy need to adapt read only route to new slaves
					cluster.backendStateChangeProxies()
				} else {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Rediscovering unsafe possibly electing old leader after cascading failure to flavor availability: %s", server.URL)
					cluster.master = server
				}
			}

		} // we have last seen master

	}
	return nil
}

func (server *ServerMonitor) RejoinPreviousSnapshot() error {
	_, err := server.JobZFSSnapBack()
	return err
}

func (server *ServerMonitor) RejoinMasterSST() error {
	cluster := server.ClusterGroup
	if cluster.Conf.AutorejoinMysqldump {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Rejoin flashback dump restore %s", server.URL)
		err := server.RejoinDirectDump()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "mysqldump flashback restore failed %s", err)
			return errors.New("Dump from master failed")
		}
	} else if cluster.Conf.AutorejoinLogicalBackup {
		err := server.JobFlashbackLogicalBackup()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "logical backup flashback restore failed %s", err)
			return errors.New("Restore from logical backup failed")
		}
	} else if cluster.Conf.AutorejoinPhysicalBackup {
		err := server.JobFlashbackPhysicalBackup()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "physical backup flashback restore failed %s", err)
			return errors.New("Restore from physical backup failed")
		}
	} else if cluster.Conf.AutorejoinZFSFlashback {
		server.RejoinPreviousSnapshot()
	} else if cluster.Conf.BackupLoadScript != "" {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Calling restore script")
		var out []byte
		out, err := exec.Command(cluster.Conf.BackupLoadScript, misc.Unbracket(server.Host), misc.Unbracket(cluster.master.Host), server.Port, server.GetCluster().GetMaster().Port).CombinedOutput()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "%s", err)
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Restore script complete %s", string(out))
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "No SST rejoin method found")
		return errors.New("No SST rejoin flashback method found")
	}

	return nil
}

func (server *ServerMonitor) RejoinScript() error {
	cluster := server.ClusterGroup
	// Call the operator's custom rejoin script.
	if server.GetCluster().Conf.RejoinScript == "" {
		return errors.New("no autorejoin-script configured")
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Calling rejoin script")
	out, err := exec.Command(cluster.Conf.RejoinScript, server.Host, server.GetCluster().GetMaster().Host, server.Port, server.GetCluster().GetMaster().Port).CombinedOutput()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "%s", err)
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Rejoin script complete: %v", string(out))
	return err
}

func (server *ServerMonitor) ReseedMasterSST() error {
	// The automatic reseed overwrites the node: it only ever fills a node proven fresh, a
	// node with data (a 1 TB replica misread as new) is never restored behind the
	// client's back (F1, #1979). Checked here so that no caller can skip it.
	if fn := server.CheckFreshNode(); !fn.Fresh {
		server.ClusterGroup.LogModulePrintf(server.ClusterGroup.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
			"Automatic restore refused on %s: not a fresh node, %s", server.URL, fn.Reason)
		return errRestoreRefused
	}
	return server.reseedWithRejoinMethod()
}

// reseedWithRejoinMethod reseeds the server with the rejoin's armed method: the direct dump from
// the master (autorejoin-mysqldump), else backup-load-script, the last logical backup
// (autorejoin-logical-backup) or the last physical one (autorejoin-physical-backup). Its callers
// decide whether the node may be overwritten: ReseedMasterSST proves it fresh, the reseed of a
// diverged replica proves it diverged (CheckDivergedReplicas, #2556).
func (server *ServerMonitor) reseedWithRejoinMethod() error {
	cluster := server.ClusterGroup
	server.DelWaitBackupCookie()
	// a new ColumnStore replica gets its schema from the master, never a dump (#2021)
	if server.isColumnstoreReplica() {
		return server.RebootstrapColumnstoreReplica()
	}
	// the method rejoinReseedMethod names: one choice for the rejoin and the divergence check
	switch cluster.rejoinReseedMethod() {
	case rejoinReseedMysqldump:
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Rejoin dump restore %s", server.URL)
		err := server.RejoinDirectDump()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "mysqldump restore failed %s", err)
			return errors.New("Dump from master failed")
		}
	case rejoinReseedScript:
		if err := server.JobReseedBackupScript(); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Reseed backup script for rejoin on %s failed: %s", server.URL, err)
		}
	case rejoinReseedLogical:
		err := server.JobReseedLogicalBackup(context.Background(), "default")
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Reseed logical for rejoin on %s failed: %s", server.URL, err)
		}
	case rejoinReseedPhysical:
		server.JobReseedPhysicalBackup("default")
	default:
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "No SST reseed method found")
		return errors.New("No SST reseed method found")
	}

	return nil
}

func (server *ServerMonitor) rejoinMasterSync(crash *Crash) error {
	cluster := server.ClusterGroup
	if server.HasGTIDReplication() {
		// testFailoverRejoinTaggedGtidDivergence (regtest/) reads the start of this line, "Found same or lower GTID", and its
		// end, " and new elected master was <FailoverIOGtid>", as the mark of the synchronous rejoin: keep its wording.
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Found same or lower GTID %s and new elected master was %s", gtid.SprintOf(server.CurrentGtid), gtid.SprintOf(crash.FailoverIOGtid))
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Found same or lower sequence %s , %s", server.BinaryLogFile, server.BinaryLogPos)
	}
	var err error
	realmaster, err := cluster.rejoinSource()
	if err != nil {
		return err
	}

	if server.HasGTIDReplication() || (realmaster.MxsHaveGtid && realmaster.IsMaxscale) {
		logs, err := server.SetReplicationGTIDCurrentPosFromServer(realmaster, LinkByRejoin)
		cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed in GTID rejoin old master in sync %s, %s", server.URL, err)
		if err != nil {
			return err
		}
	} else if cluster.Conf.MxsBinlogOn {
		opt := cluster.GetChangeMasterBaseOptForMxs(server, realmaster)
		opt.Logfile = crash.FailoverMasterLogFile
		opt.Logpos = crash.FailoverMasterLogPos
		logs, err := server.ReplicationLink().ChangeSource(SourceOf(opt), opt, LinkByRejoin)
		cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Change master positional failed in Rejoin old Master in sync to maxscale %s", err)
		if err != nil {
			return err
		}
	} else {
		// not maxscale the new master coordonate are in crash
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Change master to positional in Rejoin old Master")
		opt := cluster.GetChangeMasterBaseOptForSlave(server, realmaster, server.IsDelayed)
		opt.Mode = "POSITIONAL"
		opt.Logfile = crash.NewMasterLogFile
		opt.Logpos = crash.NewMasterLogPos
		logs, err := server.ReplicationLink().ChangeSource(SourceOf(opt), opt, LinkByRejoin)
		cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Change master positional failed in Rejoin old Master in sync %s", err)
		if err != nil {
			return err
		}
	}

	server.ReplicationLink().Start(LinkByRejoin)
	return err
}

// rejoinSource is the server a returning old master replicates from: the MaxScale
// binlog server when one is used (required), the intermediate replica of a multi-tier
// topology when there is one, else the master, as failover does without a relay.
func (cluster *Cluster) rejoinSource() (*ServerMonitor, error) {
	source := cluster.GetMaster()
	if cluster.Conf.MxsBinlogOn || cluster.Conf.MultiTierSlave {
		if relay := cluster.GetRelayServer(); relay != nil {
			source = relay
		} else if cluster.Conf.MxsBinlogOn {
			return nil, fmt.Errorf("No relay for current cluster and Maxscale Binlog Server is active")
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Multi tier slave is active but no intermediate replica found, rejoining under the master")
		}
	}
	if source == nil {
		return nil, fmt.Errorf("No master found for rejoin")
	}
	return source, nil
}

func (server *ServerMonitor) rejoinMasterFlashBack(crash *Crash) error {
	cluster := server.ClusterGroup
	// The rewind ends on the position the new master received from this server at the
	// failover: without one (an operator-chosen flashback on a crash that did not record it),
	// gtid_slave_pos would be emptied or left behind the server's own transactions, which the
	// new master then sends again (#2554). Refused before anything is changed.
	if crash.FailoverIOGtid == nil || len(*crash.FailoverIOGtid) == 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Flashback of %s refused: the crash recorded no GTID received from it by the new master, no position to rewind to", server.URL)
		return errors.New("flashback refused: no failover GTID recorded for the crash")
	}
	// Resolved before the flashback: a rewound server with nowhere to replicate from
	// is worse than one left as it was.
	realmaster, err := cluster.rejoinSource()
	if err != nil {
		return err
	}

	if _, err := os.Stat(cluster.GetMysqlBinlogPath()); os.IsNotExist(err) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "File does not exist %s", cluster.GetMysqlBinlogPath())
		return err
	}
	if _, err := os.Stat(cluster.GetMysqlclientPath()); os.IsNotExist(err) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "File does not exist %s", cluster.GetMysqlclientPath())
		return err
	}

	binlogArgs := make([]string, 0)
	binlogArgs = append(binlogArgs, "--flashback", "--to-last-log", cluster.Conf.WorkingDir+"/"+cluster.Name+"-server"+strconv.FormatUint(uint64(server.ServerID), 10)+"-"+crash.FailoverMasterLogFile)
	binlogCmd := exec.Command(cluster.GetMysqlBinlogPath(), misc.RemoveEmptyString(binlogArgs)...)

	clientCmd := exec.Command(cluster.GetMysqlclientPath(), server.flashbackReplayArgs()...)

	// F11: the replay as one shell pipeline the operator can run by hand, password redacted.
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "FlashBack: %s | %s", redactedCommandLine(binlogCmd.Args), redactedCommandLine(clientCmd.Args))

	decoded, err := binlogCmd.StdoutPipe()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Error opening pipe: %s", err)
		return err
	}
	// the transactions the replay received, counted on the way (guard "replay")
	replayed := &flashbackTxCounter{}
	clientCmd.Stdin = io.TeeReader(decoded, replayed)
	if err := binlogCmd.Start(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Failed mysqlbinlog command: %s at %s", err, binlogCmd.Path)
		return err
	}
	if err := clientCmd.Run(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Error starting client: %s at %s", err, clientCmd.Path)
		return err
	}
	// a mariadb-binlog that died half-way fed the client part of the rewind: never position it
	if err := binlogCmd.Wait(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Failed mysqlbinlog command: %s at %s", err, binlogCmd.Path)
		return err
	}
	target := crash.FailoverIOGtid.Sprint()
	plan, err := server.flashbackDropPlan(crash, binlogArgs[len(binlogArgs)-1], target, replayed.Transactions())
	if err != nil {
		return err // the lost transactions are not saved: no RESET MASTER, nothing else (ERR00141)
	}
	if plan != nil {
		// a hard gate: the lost transactions are archived, whole, before their binary log is dropped
		if err := server.saveLostEventsBeforeDrop(crash, plan); err != nil {
			return err
		}
	}
	if err := server.positionAfterFlashback(target, plan); err != nil {
		return err
	}
	var logs string
	var err2 error
	if server.MxsHaveGtid || !server.IsMaxscale {
		logs, err2 = server.SetReplicationGTIDSlavePosFromServer(realmaster, LinkByRejoin)
	} else {
		logs, err2 = server.SetReplicationFromMaxscaleServer(realmaster, LinkByRejoin)
	}
	cluster.LogSQL(logs, err2, server.URL, "Rejoin", config.LvlInfo, "Failed SetReplicationGTIDSlavePosFromServer on %s: %s", server.URL, err2)
	if err2 != nil {
		return err2
	}
	logs, err = server.ReplicationLink().Start(LinkByRejoin)
	cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlInfo, "Failed stop slave on %s: %s", server.URL, err)

	return nil
}

// flashbackReplayArgs are the mariadb client arguments of the flashback replay: the monitoring
// user (GetDumpCredentials), the server's TLS, and sql_log_bin=0 as the session's init command.
// The rewind is not written to the old master's binary log: written there, it took new GTIDs
// in the master's domain (132 reversed transactions took 1204113 to 1204244 on a test cluster,
// 2026-11-27), past the position the rejoin sets, and gtid_strict_mode refused the
// gtid_slave_pos (1947). The rewound events are not replication: the new master never had them.
func (server *ServerMonitor) flashbackReplayArgs() []string {
	args := server.ClusterGroup.GetDumpCredentials(server)
	args = append(args, server.GetSSLClientParam("client")...)
	args = append(args, "--init-command="+dbhelper.SessionNoBinlog)
	return misc.RemoveEmptyString(args)
}

// redactedCommandLine is a command as the operator types it again (F11): each word quoted for a
// POSIX shell, the password replaced with XXXX (F10).
func redactedCommandLine(args []string) string {
	words := make([]string, 0, len(args))
	for _, a := range args {
		if strings.HasPrefix(a, "--password=") {
			a = "--password=XXXX"
		}
		if strings.ContainsAny(a, " \t'\"$`\\;|&<>()*?") {
			a = shellSingleQuote(a)
		}
		words = append(words, a)
	}
	return strings.Join(words, " ")
}

// positionAfterFlashback sets the rewound old master's apply position, target (what the new
// master had received from it at the failover), once the flashback replay ended complete.
//
// The flashback output carries no GTID: its replay takes new ones unless sql_log_bin=0
// (flashbackReplayArgs). The binary log still holds the lost transactions themselves, written
// before the crash, past target in the master's domain: with gtid_strict_mode, MariaDB refuses
// the gtid_slave_pos (error 1947; a warning only without strict mode) and then refuses to log
// the new master's events with those sequences (1950); without strict mode gtid_current_pos
// stays on them and a CURRENT_POS link would skip the new master's. With a plan (flashbackDropPlan:
// every guard passed), when gtid_binlog_pos is past target in a domain, the binary log is
// dropped and brought back to target: RESET MASTER, then SET GLOBAL gtid_binlog_state = target.
// The lost transactions stay saved by repman with the crash; the binlog continuity of the server
// is lost until its next backup (WARN0364, and a binlog gap in the archive when one is attached,
// F12). Without a plan the binary log is kept (the behaviour before). No replication channel is
// touched here: the caller repoints the link (SetReplicationGTIDSlavePosFromServer: stop,
// CHANGE MASTER to the new master with SLAVE_POS, then start).
func (server *ServerMonitor) positionAfterFlashback(target string, plan *flashbackDropFacts) error {
	cluster := server.ClusterGroup
	binlogPos, logs, err := dbhelper.GetVariableByName(server.Conn, "GTID_BINLOG_POS", server.DBVersion)
	cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Could not read gtid_binlog_pos on %s: %s", server.URL, err)
	if err != nil {
		return err
	}
	if ahead := parentBackupBehind(target, binlogPos); ahead != "" && plan == nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
			"Rejoin flashback %s: binary log at %s past %s (%s) kept: with gtid_strict_mode the position is refused", server.URL, binlogPos, target, ahead)
	} else if ahead != "" {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
			"Rejoin flashback %s: binary log at %s holds the lost transactions past %s (%s), dropped and set to %s", server.URL, binlogPos, target, ahead, target)
		oldest, newest := server.BinaryLogFileOldest, server.BinaryLogFile
		logs, err = server.ResetMaster()
		cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed to reset the binary log of %s after the flashback: %s", server.URL, err)
		if err != nil {
			return err
		}
		// the binlogs are gone from here on: the reset is recorded (WARN0364, binlog gaps) before
		// the state is set, so a refused SET leaves the drop tracked, never silent
		reset := &flashbackBinlogReset{GTID: target, At: time.Now(), From: oldest, To: newest, Transactions: len(plan.Saved), Copy: plan.Copy}
		server.flashbackBinlogReset.Store(reset)
		server.flashbackDropRefused.Store(nil)
		server.flashbackUnsaved.Store(nil)
		logs, err = dbhelper.SetGTIDBinlogState(server.Conn, target)
		cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed SET GLOBAL gtid_binlog_state = '%s' on %s: %s", target, server.URL, err)
		reason := "binary log dropped by the flashback rejoin, gtid_binlog_state set to " + target
		if err != nil {
			failed := *reset
			failed.GTID = fmt.Sprintf("nothing (SET GLOBAL gtid_binlog_state = '%s' failed: %s)", target, err)
			server.flashbackBinlogReset.Store(&failed)
			reason = "binary log dropped by the flashback rejoin, gtid_binlog_state not set: " + err.Error()
		}
		cluster.noteBinlogGap(server, oldest, reason)
		cluster.noteBinlogGap(server, newest, reason)
		if err != nil {
			return err
		}
	}
	logs, err = server.ReplicationLink().SetPosition(Position{GTID: target}, LinkByRejoin)
	cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed SET GLOBAL gtid_slave_pos = \"%s\" on %s: %s", target, server.URL, err)
	return err
}

func (server *ServerMonitor) RejoinDirectDump() error {
	if err := server.refuseColumnstoreReplicaDump(); err != nil {
		return err
	}
	cluster := server.ClusterGroup
	var err3 error
	var logs string

	if server.HasAnyReseedingState() {
		return fmt.Errorf("Server is in reseeding state by %s", server.IsReseeding)
	}

	tool := "direct"

	server.SetInReseedBackup(tool)

	if _, err := os.Stat(cluster.GetMysqlDumpPath()); os.IsNotExist(err) {
		if server.HasReseedingState(tool) {
			server.SetInReseedBackup("")
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "File does not exist %s", cluster.GetMysqlDumpPath())
		return err
	}

	if _, err := os.Stat(cluster.GetMysqlclientPath()); os.IsNotExist(err) {
		if server.HasReseedingState(tool) {
			server.SetInReseedBackup("")
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "File does not exist %s", cluster.GetMysqlclientPath())
		return err
	}

	realmaster := cluster.master
	if cluster.Conf.MxsBinlogOn || cluster.Conf.MultiTierSlave {
		realmaster = cluster.GetRelayServer()
	}

	if realmaster == nil {
		if server.HasReseedingState(tool) {
			server.SetInReseedBackup("")
		}
		return errors.New("No master defined exiting rejoin direct dump ")
	}
	// done change master just to set the host and port before dump; on the position that does
	// not replay the server's own transactions, in case the dump stops before it sets its own
	// (an old master's replica position is behind what it wrote: #2554)
	if server.MxsHaveGtid || !server.IsMaxscale {
		logs, err3 = server.SetReplicationGTIDRejoinPosFromServer(realmaster, LinkByRejoin)
		cluster.LogSQL(logs, err3, server.URL, "Rejoin", config.LvlInfo, "Failed SetReplicationGTIDRejoinPosFromServer on %s: %s", server.URL, err3)

	} else {
		opt := cluster.GetChangeMasterBaseOptForMxs(server, realmaster)
		opt.Logfile = realmaster.FailoverMasterLogFile
		opt.Logpos = realmaster.FailoverMasterLogPos

		logs, err3 = server.ReplicationLink().ChangeSource(SourceOf(opt), opt, LinkByRejoin)
		cluster.LogSQL(logs, err3, server.URL, "Rejoin", config.LvlErr, "Failed change master maxscale on %s: %s", server.URL, err3)
	}
	if err3 != nil {
		if server.HasReseedingState(tool) {
			server.SetInReseedBackup("")
		}
		return err3
	}
	// dump here
	backupserver := cluster.GetBackupServer()
	if backupserver == nil {
		go cluster.JobRejoinMysqldumpFromSource(cluster.master, server)
	} else {
		go cluster.JobRejoinMysqldumpFromSource(backupserver, server)
	}
	return nil
}

func (server *ServerMonitor) rejoinMasterIncremental(crash *Crash) error {
	cluster := server.ClusterGroup
	if server.GetCluster().GetConf().AutorejoinForceRestore {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Cancel incremental rejoin server %s caused by force backup restore  ", server.URL)
		return errors.New("autorejoin-force-restore is on can't just rejoin from current pos")
	}

	// testFailoverRejoinTaggedGtidDivergence (regtest/) tells the branch a rejoin took from the general-log lines of one
	// attempt: it reads the start line below (which must end with the server URL), the "Crash info" line and, in it, the %+v field names
	// URL, ElectedMasterURL, UnixTimestamp, FailoverIOGtidString and ArchiveDir of Crash, and the end line of the attempt ("Rejoin of ... ended:",
	// crash.go). It reads them from the general-log ring, which can drop lines, and not every loss is detected: keep their wording and those field names.
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Rejoin master incremental %s", server.URL)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Crash info %+v", crash)
	server.Refresh()
	if cluster.Conf.ReadOnly && !server.IsIgnoredReadonly() {
		logs, err := server.SetReadOnly()
		cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed to set read only on server %s, %s ", server.URL, err)
	}

	if crash.FailoverIOGtid != nil {
		server.logRejoinGtidSequences(crash)
	}
	if !server.isReplicationAheadOfMasterElection(crash) || cluster.Conf.MxsBinlogOn {
		server.rejoinMasterSync(crash)
		return nil
	} else {
		// don't try flashback on old style replication that are ahead jump to SST
		if !server.HasGTIDReplication() {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Incremental canceled caused by old style replication")
			return errors.New("Incremental canceled caused by old style replication")
		}
	}
	if crash.FailoverIOGtid != nil {
		// cluster.master.FailoverIOGtid.GetSeqServerIdNos(uint64(server.ServerID)) == 0
		// lookup in crash recorded is the current master
		if crash.FailoverIOGtid.GetSeqServerIdNos(uint64(server.ServerID)) == 0 {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Cascading failover, consider we cannot flashback")
			cluster.canFlashBack = false
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Found server ID in rejoining ID %d and crash FailoverIOGtid %s Master %s", server.ServerID, crash.FailoverIOGtid.Sprint(), cluster.master.URL)
		}
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Old server GTID for flashback not found")
	}
	if why := crash.notFlashbackable(); why != "" {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "No flashback rejoin of %s: %s", server.URL, why)
		return errors.New("Flashback refused: " + why)
	}
	if crash.FailoverIOGtid != nil && cluster.canFlashBack && cluster.Conf.AutorejoinFlashback && cluster.Conf.AutorejoinBackupBinlog {
		err := server.rejoinMasterFlashBack(crash)
		if err == nil {
			return nil
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Flashback rejoin failed: %s", err)
		return fmt.Errorf("Flashback failed: %w", err)
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "No flashback rejoin can flashback %t, autorejoin-flashback %t autorejoin-backup-binlog %t", cluster.canFlashBack, cluster.Conf.AutorejoinFlashback, cluster.Conf.AutorejoinBackupBinlog)
		return errors.New("Flashback disabled")
	}

}

// rejoinResultOf maps an SST/reseed error to a rejoin result code for finishRejoin.
func rejoinResultOf(err error) string {
	if err != nil {
		return RejoinResultNoMethod
	}
	return RejoinResultSuccess
}

// recordOrDeferRejoin records the rejoin outcome NOW, or defers it when an async
// reseed is still in flight.
//
// EVERY rejoin reseed method (RejoinDirectDump → JobRejoinMysqldumpFromSource,
// ProcessReseedPhysical → WaitAndSendSST/SSTRunSender, ProcessReseedLogical) arms a
// DETACHED goroutine and returns nil before the restore finishes — so err here is
// NOT the outcome. If a reseed is in flight (HasAnyReseedingState), we set
// reseedFromRejoin and defer: reconcileDeferredRejoinReseeds records finishRejoin
// from OBSERVED health once the reseed completes (IsReseeding clears). Only when the
// arm itself failed (err != nil, no reseed in flight) do we record here immediately.
// Never a retry — one-shot either way; RejoinMaster holds the one-shot while
// reseedFromRejoin is set.
func (cluster *Cluster) recordOrDeferRejoin(server *ServerMonitor, err error) {
	if err == nil && server.HasAnyReseedingState() {
		server.reseedFromRejoin.Store(true)
		server.rejoinReseedStart.Store(time.Now().UnixNano())
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
			"Rejoin of %s: async reseed in flight — outcome recorded at reseed completion", server.URL)
		return
	}
	cluster.finishRejoin(server.URL, rejoinResultOf(err))
}

// rejoinWithMethod runs the OPERATOR-CHOSEN recovery method for a re-armed crash,
// persists the delta archive, ends attached read-only, and records the outcome via
// finishRejoin (one-shot as always). Every method is runnable on any crash.
func (server *ServerMonitor) rejoinWithMethod(crash *Crash) {
	cluster := server.ClusterGroup
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Operator rejoin of %s via method %q", server.URL, crash.RejoinMethod)
	var err error
	switch crash.RejoinMethod {
	case RejoinMethodFlashback:
		err = server.rejoinMasterFlashBack(crash)
	case RejoinMethodLogicalDump:
		err = server.RejoinDirectDump()
	case RejoinMethodLogicalBkp:
		err = server.JobFlashbackLogicalBackup()
	case RejoinMethodPhysicalBkp:
		err = server.JobFlashbackPhysicalBackup()
	case RejoinMethodIgnoreForce:
		// Discard the divergent tail (operator accepts the data loss): RESET MASTER wipes
		// this server's own binlog/GTID history, then re-slave with the SAME full-config
		// CHANGE MASTER the auto path / flashback use (SetReplicationGTIDSlavePosFromServer
		// carries SSL, delay, channel) — RESET MASTER alone does not re-attach. A server that
		// wrote as a master past its replica position resumes from what the new master received
		// from it (resetMasterKeepingReplicaPosition), never from that old replica position:
		// SLAVE_POS there made the new master send its own transactions again (#2554).
		logs, e := server.resetMasterKeepingReplicaPosition(crash, LinkByRejoin)
		cluster.LogSQL(logs, e, server.URL, "Rejoin", config.LvlErr, "ignore-delta-force: RESET MASTER on %s failed: %s", server.URL, e)
		if e == nil {
			logs, e = server.SetReplicationGTIDSlavePosFromServer(cluster.master, LinkByRejoin)
			cluster.LogSQL(logs, e, server.URL, "Rejoin", config.LvlErr, "ignore-delta-force: CHANGE MASTER on %s failed: %s", server.URL, e)
		}
		if e == nil {
			logs, e = server.ReplicationLink().Start(LinkByRejoin)
			cluster.LogSQL(logs, e, server.URL, "Rejoin", config.LvlInfo, "ignore-delta-force: START SLAVE on %s: %s", server.URL, e)
		}
		err = e
	case RejoinMethodResetReslave:
		// EXACTLY the server-menu repair, combined: reset-master (node.ResetMaster) then
		// start-slave (node.StartSlave). StartSlave RESUMES the replication already
		// configured on this server, so multi-source / named channels / MASTER_DELAY are
		// preserved. Do NOT re-CHANGE MASTER via attachAsReadOnlySlave below — that would
		// flatten a complex topology to one default channel. End here like the menu. A server
		// that wrote as a master past its replica position gets the position it resumes from
		// set after the reset (resetMasterKeepingReplicaPosition): START SLAVE on the old one
		// replayed its own transactions (#2554). A position it cannot read stops here.
		logs, rmErr := server.resetMasterKeepingReplicaPosition(crash, LinkByRejoin)
		cluster.LogSQL(logs, rmErr, server.URL, "Rejoin", config.LvlErr, "reset-master-reslave: RESET MASTER on %s failed: %s", server.URL, rmErr)
		if rmErr != nil {
			cluster.finishRejoin(server.URL, RejoinResultFailed)
			cluster.backendStateChangeProxies()
			return
		}
		logs, ssErr := server.ReplicationLink().Start(LinkByRejoin)
		cluster.LogSQL(logs, ssErr, server.URL, "Rejoin", config.LvlErr, "reset-master-reslave: START SLAVE on %s failed: %s", server.URL, ssErr)
		err = rmErr
		if err == nil {
			err = ssErr
		}
		cluster.finishRejoin(server.URL, rejoinResultOf(err))
		cluster.backendStateChangeProxies()
		return
	case RejoinMethodBootstrapFTWRL:
		// Re-bootstrap the WHOLE master-slave topology (FTWRL on the master before
		// RESET MASTER). Unlike the single-server methods, BootstrapReplication rebuilds
		// the entire topology and re-slaves THIS server itself — so it must NOT be
		// followed by the single-server attachAsReadOnlySlave below (that second CHANGE
		// MASTER fights the setup the bootstrap just built, which is why the menu path
		// worked and this one did not). End here, like the menu action.
		err = cluster.BootstrapReplication(true, true)
		cluster.finishRejoin(server.URL, rejoinResultOf(err))
		cluster.backendStateChangeProxies()
		return
	case RejoinMethodScript:
		// Run the operator's custom autorejoin-script; behaviour is up to the script.
		err = server.RejoinScript()
	default:
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Unknown rejoin method %q for %s", crash.RejoinMethod, server.URL)
		err = errors.New("unknown rejoin method")
	}
	if cluster.Conf.AutorejoinBackupBinlog {
		server.saveBinlog(crash)
	}
	if errors.Is(err, errLostEventsNotSaved) {
		// stopped before RESET MASTER (ERR00141): the server is left as it is, no attach
		cluster.finishRejoin(server.URL, RejoinResultFailed)
		cluster.backendStateChangeProxies()
		return
	}
	// Mirror the auto-rejoin path exactly: on SUCCESS the method has already re-slaved
	// this server itself (its own full-config CHANGE MASTER + START SLAVE), so add NO
	// second attach — that was the duplicate. Only on FAILURE fall back to
	// attachAsReadOnlySlave so a failed rejoin never leaves a floating writable
	// standalone (strict mode then protects a divergent tail as SlaveErr).
	result := RejoinResultSuccess
	if crash.DeltaAnalyzed && !crash.Diverged() {
		result = RejoinResultNoDivergence
	}
	if err != nil {
		result = RejoinResultNoMethod
		if crash.DeltaAnalyzed && crash.Diverged() && !crash.DeltaFlashable {
			result = RejoinResultNotFlashback
		}
		// its error is logged inside; the result is already a failure
		server.attachAsReadOnlySlave(cluster.master)
	}
	cluster.finishRejoin(server.URL, result)
	cluster.backendStateChangeProxies()
}

// attachAsReadOnlySlave ends a rejoin by CHANGE MASTER to the elected master and
// starting replication, read-only — ALWAYS, even for a diverged / not-flashback-able
// tail. A rejoin must never leave a writable, unattached standalone. GTID strict
// mode is the protection (Stephane): a divergent old master goes SlaveErr (the
// out-of-order sequence is refused, no corruption) instead of drifting as a second
// writable master; the operator then resolves the SlaveErr via the manual-repair
// state (WARN0186) or an explicit re-arm with a chosen method. Returns the CHANGE MASTER
// error: the server is then fenced read-only but not replicating.
func (server *ServerMonitor) attachAsReadOnlySlave(master *ServerMonitor) error {
	cluster := server.ClusterGroup
	if master == nil || master.URL == server.URL {
		return nil
	}
	logs, err := server.SetReadOnly()
	cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed to fence %s read-only before attach: %s", server.URL, err)
	logs, err = server.SetReplicationGTIDCurrentPosFromServer(master, LinkByRejoin)
	if err != nil {
		cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed CHANGE MASTER of %s to %s: %s", server.URL, master.URL, err)
		return err
	}
	logs, err = server.ReplicationLink().Start(LinkByRejoin)
	cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlInfo, "Started replication of %s under %s (strict mode protects a divergent tail as SlaveErr): %s", server.URL, master.URL, err)
	return nil
}

func (server *ServerMonitor) rejoinMasterAsSlave() error {
	cluster := server.ClusterGroup
	if cluster.Conf.MultiMasterGrouprep {
		// A group member rejoins the group, never through an asynchronous channel: a
		// running channel makes START GROUP_REPLICATION fail on a secondary (#2170). The
		// same rejoin as when a master is known; no channel is created, stopped or changed.
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Group replication rejoin: %s joins the group", server.URL)
		_, err := server.GroupReplication().Start(LinkByRejoin)
		return err
	}
	realmaster := cluster.lastmaster
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Rejoining old master server %s to saved master %s", server.URL, realmaster.URL)
	logs, err := server.SetReadOnly()
	cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed to set read only on server %s, %s ", server.URL, err)
	if err == nil {
		logs, err = server.SetReplicationGTIDCurrentPosFromServer(realmaster, LinkByRejoin)
		cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed to autojoin indirect master server %s, stopping slave as a precaution %s ", server.URL, err)
		if err == nil {
			logs, err = server.ReplicationLink().Start(LinkByRejoin)
			cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed to stop slave on erver %s, %s ", server.URL, err)
		} else {

			return err
		}
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Rejoin master as slave can't set read only %s", err)
		return err
	}
	return nil
}

func (server *ServerMonitor) rejoinSlaveChangePassword(ss *dbhelper.SlaveStatus) error {
	cluster := server.ClusterGroup
	logs, err := server.ReplicationLink().RotateCredential(LinkByRejoin)
	cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Change master for password rotation : %s", err)
	if err != nil {
		return err
	}

	return nil
}

func (server *ServerMonitor) rejoinSlave(ss dbhelper.SlaveStatus) error {
	// Test if slave not connected to current master
	cluster := server.ClusterGroup
	defer func() {
		cluster.rejoinCond.Send <- true
	}()

	if server.IsPostgreSQLHost() {
		// a PostgreSQL standby follows whom its primary_conninfo names: nothing to repoint here
		return nil
	}
	if cluster.rejoinHeldByBootstrap(server, "rejoin of the replica") {
		return nil
	}
	if cluster.GetTopology() == config.TopoMultiMasterRing || cluster.GetTopology() == config.TopoMultiMasterWsrep {
		if cluster.GetTopology() == config.TopoMultiMasterRing {
			server.RejoinLoop()
		}
		if cluster.GetTopology() == config.TopoMultiMasterWsrep {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Rejoining replica %s ignored caused by wsrep protocol", server.URL)
		}
		return nil

	}
	mycurrentmaster, _ := cluster.GetMasterFromReplication(server)
	if mycurrentmaster == nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "No master found from replication")
		return errors.New("No master found from replication")
	}
	if cluster.master != nil && cluster.master.Id != server.Id {
		if cluster.master.URL == mycurrentmaster.URL {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Cancel rejoin, found same leader already from replication %s	", mycurrentmaster.URL)
			return errors.New("Same master found from replication")
		}
		//Found slave to rejoin
		cluster.SetState("ERR00067", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(clusterError["ERR00067"], server.URL, server.PrevState, ss.SlaveIORunning.String, cluster.master.URL), ErrFrom: "REJOIN"})
		if cluster.master.IsDown() && !cluster.Conf.FailRestartUnsafe {
			server.HaveNoMasterOnStart = true
		}
		if !mycurrentmaster.IsMaxscale && !cluster.Conf.MultiTierSlave && cluster.Conf.ReplicationNoRelay {

			if server.HasGTIDReplication() {
				crash := cluster.getCrashFromMaster(cluster.master.URL)
				if crash == nil {
					// Without a failover electing the master, a replica can still sit on the
					// wrong source (a peer failover, a manual change). When that source is
					// itself a replica of the master, the replica applies the master's own
					// stream and moves up by GTID. Any other source (an old master after a
					// split brain) still needs the crash record.
					source, _ := cluster.GetMasterFromReplication(mycurrentmaster)
					if !mycurrentmaster.IsSlave || source == nil || source.Id != cluster.master.Id {
						cluster.SetState("ERR00065", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(clusterError["ERR00065"], server.URL, cluster.master.URL), ErrFrom: "REJOIN"})
						return errors.New("No Crash info on current master")
					}
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "No crash info on current master: %s replicates from %s, a replica of the current master", server.URL, mycurrentmaster.URL)
				} else {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Crash info on current master %+v", crash)
				}
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Found slave to rejoin %s slave was previously in state %s replication io thread %s, pointing currently to %s", server.URL, server.PrevState, ss.SlaveIORunning.String, cluster.master.URL)

				realmaster := cluster.master
				// A SLAVE IS ALWAY BEHIND MASTER
				//		slave_gtid := server.CurrentGtid.GetSeqServerIdNos(uint64(server.GetReplicationServerID()))
				//		master_gtid := crash.FailoverIOGtid.GetSeqServerIdNos(uint64(server.GetReplicationServerID()))
				//	if slave_gtid < master_gtid {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Rejoining slave %s via GTID", server.URL)
				logs, err := server.ReplicationLink().Stop(LinkByRejoin)
				cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed to stop slave server %s, stopping slave as a precaution %s", server.URL, err)
				if err == nil {
					// a "replica" that wrote as a master past its replica position (an old master
					// whose link was kept) resumes on its current position (#2554)
					logs, err := server.SetReplicationGTIDRejoinPosFromServer(realmaster, LinkByRejoin)
					cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed to autojoin indirect slave server %s, stopping slave as a precaution %s", server.URL, err)
					if err == nil {
						logs, err := server.ReplicationLink().Start(LinkByRejoin)
						cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed to start  slave server %s, stopping slave as a precaution %s", server.URL, err)
					}
				}
			} else {
				if mycurrentmaster.State != stateFailed && mycurrentmaster.IsSlave {
					// No GTID compatible solution stop relay master wait apply relay and move to real master
					logs, err := mycurrentmaster.ReplicationLink().Stop(LinkByRejoin)
					cluster.LogSQL(logs, err, mycurrentmaster.URL, "Rejoin", config.LvlErr, "Failed to stop slave on relay server  %s: %s", mycurrentmaster.URL, err)
					if err == nil {
						logs, err2 := server.ReplicationLink().WaitCaughtUp(Position{File: mycurrentmaster.BinaryLogFile, Pos: mycurrentmaster.BinaryLogPos}, 3600*time.Second)
						if waitEndedWithoutError(err2) {
							err2 = nil
						}
						cluster.LogSQL(logs, err2, server.URL, "Rejoin", config.LvlErr, "Failed positional rejoin wait pos %s %s", server.URL, err2)
						if err2 == nil {
							myparentss, _ := mycurrentmaster.GetSlaveStatus(mycurrentmaster.ReplicationSourceName)

							logs, err := server.ReplicationLink().Stop(LinkByRejoin)
							cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed to stop slave on server %s: %s", server.URL, err)
							cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Doing Positional switch of slave %s", server.URL)
							opt := cluster.GetChangeMasterBaseOptForSlave(server, cluster.master, server.IsDelayed)
							opt.Mode = "POSITIONAL"
							opt.Logfile = myparentss.MasterLogFile.String
							opt.Logpos = myparentss.ReadMasterLogPos.String
							logs, changeMasterErr := server.ReplicationLink().ChangeSource(SourceOf(opt), opt, LinkByRejoin)

							cluster.LogSQL(logs, changeMasterErr, server.URL, "Rejoin", config.LvlErr, "Rejoin Failed doing Positional switch of slave %s: %s", server.URL, changeMasterErr)

						}
						logs, err = server.ReplicationLink().Start(LinkByRejoin)
						cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed to start slave on %s: %s", server.URL, err)

					}
					mycurrentmaster.ReplicationLink().Start(LinkByRejoin)
					cluster.LogSQL(logs, err, mycurrentmaster.URL, "Rejoin", config.LvlErr, "Failed to start slave on %s: %s", mycurrentmaster.URL, err)

					if server.IsMaintenance {
						server.SwitchMaintenance()
					}
					// if consul or internal proxy need to adapt read only route to new slaves
					cluster.backendStateChangeProxies()

				} else {
					//Adding state waiting for old master to rejoin in positional mode
					// this state prevent crash info to be removed
					cluster.SetState("ERR00049", state.State{ErrType: "ERROR", ErrDesc: clusterError["ERR00049"], ErrFrom: "TOPO"})
				}
			}
		}
	}
	// In case of state change, reintroduce the server in the slave list
	if server.PrevState == stateFailed || server.PrevState == stateUnconn || server.PrevState == stateSuspect {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Set stateSlave from rejoin slave %s", server.URL)
		server.SetState(stateSlave)
		server.FailCount = 0
		if server.PrevState != stateSuspect {
			cluster.slaves = append(cluster.slaves, server)
		}
		if cluster.Conf.ReadOnly {
			ctx, cancel := context.WithTimeout(context.Background(), cluster.dbExecTimeout())
			logs, err := dbhelper.SetReadOnly(ctx, server.Conn, true)
			cancel()
			cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Failed to set read only on server %s, %s ", server.URL, err)
			if err != nil {

				return err
			}
		}
	}

	return nil
}

// setRejoinBound sets the rejoin gate of ctx for server (#2365): the position a restored
// backup must not pass, what the new primary had received from server at the failover (the
// FailoverIOGtid of the first working crash of server's URL, the one the rejoin runs), and
// the new primary and failover time, whose later backups pass whatever their position. No
// gate when server is not MariaDB, does not replicate with GTID (positional replication:
// not analysed, the behaviour before the gate is kept; a GTID position can be the wrong
// tool there), has no working crash (not a rejoin), or its crash has no FailoverIOGtid (not
// captured at the failover: the behaviour before the gate).
func (server *ServerMonitor) setRejoinBound(ctx *ResolveContext) {
	cluster := server.ClusterGroup
	if !server.IsMariaDB() || !server.HasGTIDReplication() {
		return
	}
	crash := cluster.getCrashFromJoiner(server.URL)
	if crash == nil || crash.FailoverIOGtid == nil || len(*crash.FailoverIOGtid) == 0 {
		return
	}
	ctx.RejoinBoundGtid = crash.FailoverIOGtid.Sprint()
	ctx.RejoinElectedURL = crash.ElectedMasterURL
	ctx.RejoinFailoverTs = crash.UnixTimestamp
}

// hasGtidIdentity tells whether the GTIDs of the server are identified by its UUID and their tag (MySQL and Percona 5.7 and later), as
// GetUniversalGtidServerID gives their ServerID and as the crash record is made (FailoverIOGtid is then a gtid.NewMySQLList): one UUID
// is several entries of a list, its untagged group and each of its tags. MariaDB (one position per domain, the real server_id) and the
// other versions are not.
func (server *ServerMonitor) hasGtidIdentity() bool {
	return server.DBVersion.IsMySQLOrPerconaGreater57()
}

// gtidOfServer returns the entries of l that belong to serverID, in the order of l.
func gtidOfServer(l gtid.List, serverID uint64) gtid.List {
	var own gtid.List
	for _, g := range l {
		if g.ServerID == serverID {
			own = append(own, g)
		}
	}
	return own
}

// gtidHasSequence tells whether l holds a sequence above zero for serverID, under any of its identities.
func gtidHasSequence(l gtid.List, serverID uint64) bool {
	for _, g := range l {
		if g.ServerID == serverID && g.SeqNo > 0 {
			return true
		}
	}
	return false
}

// gtidFirstAhead looks, identity by identity (ServerID and DomainID: the untagged group of a UUID and each of its tags), for an entry
// of serverID in current that is beyond recorded: a sequence above the highest one recorded for the same identity, or above zero for an
// identity that recorded does not hold. It returns the first such entry of current and the sequence recorded for its identity
// (inRecorded is false when there is none). The entries of other servers do not count, a lower sequence of one identity does not offset
// a higher one of another, and neither list is modified. It compares the upper endpoints the lists hold, not the intervals.
func gtidFirstAhead(current, recorded gtid.List, serverID uint64) (ahead gtid.Gtid, recordedSeq uint64, inRecorded, found bool) {
	highest := make(map[gtid.Identity]uint64, len(recorded))
	for _, g := range recorded {
		if s, ok := highest[g.Identity()]; g.ServerID == serverID && (!ok || g.SeqNo > s) {
			highest[g.Identity()] = g.SeqNo
		}
	}
	for _, g := range current {
		if g.ServerID != serverID || g.SeqNo == 0 {
			continue
		}
		if s, ok := highest[g.Identity()]; !ok || g.SeqNo > s {
			return g, s, ok, true
		}
	}
	return gtid.Gtid{}, 0, false, false
}

// logRejoinGtidSequences logs the GTID sequences of the rejoining server and of the crash record that the comparison reads. For GTIDs
// identified by UUID and tag it logs every identity of the server (domain-server-seq), not the sequence of the first entry alone.
func (server *ServerMonitor) logRejoinGtidSequences(crash *Crash) {
	cluster := server.ClusterGroup
	if server.hasGtidIdentity() {
		serverID := server.GetUniversalGtidServerID()
		identities := func(l gtid.List) string {
			if s := gtidOfServer(l, serverID).Sprint(); s != "" {
				return s
			}
			return "none"
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Rejoined GTID identities (domain-server-seq) %s from server id %d", identities(*server.CurrentGtid), serverID)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Crash Saved GTID identities (domain-server-seq) %s from server id %d", identities(*crash.FailoverIOGtid), serverID)
		return
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Rejoined GTID sequence  %d from server id %d", server.CurrentGtid.GetSeqServerIdNos(server.GetUniversalGtidServerID()), server.GetUniversalGtidServerID())
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Crash Saved GTID sequence %d from server id %d", crash.FailoverIOGtid.GetSeqServerIdNos(server.GetUniversalGtidServerID()), server.GetUniversalGtidServerID())
}

// isMySQLGtidAheadOfMasterElection is isReplicationAheadOfMasterElection for GTIDs identified by UUID and tag: the returning server is
// ahead when any of its identities is beyond the executed set recorded at the election, whichever one it is.
func (server *ServerMonitor) isMySQLGtidAheadOfMasterElection(crash *Crash) bool {
	cluster := server.ClusterGroup
	serverID := server.GetUniversalGtidServerID()
	// FailoverIOGtid is fetch at failover from the executed set of the new master
	// If the server can't be found in it, or with no sequence, can state cascading master failover
	if !gtidHasSequence(*crash.FailoverIOGtid, serverID) {
		// testFailoverRejoinTaggedGtidDivergence (regtest/) reads this line as a boundary without the returning server and
		// gives no verdict on the attempt: keep its wording.
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Cascading failover, found empty GTID, forcing full state transfer")
		return true
	}
	ahead, recordedSeq, inRecorded, found := gtidFirstAhead(*server.CurrentGtid, *crash.FailoverIOGtid, serverID)
	if !found {
		return false
	}
	if inRecorded {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Rejoining node seq %d, master seq %d on GTID domain %d of server id %d", ahead.SeqNo, recordedSeq, ahead.DomainID, ahead.ServerID)
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Rejoining node seq %d, master has no seq on GTID domain %d of server id %d", ahead.SeqNo, ahead.DomainID, ahead.ServerID)
	}
	return true
}

func (server *ServerMonitor) isReplicationAheadOfMasterElection(crash *Crash) bool {
	cluster := server.ClusterGroup
	if server.UsedGtidAtElection(crash) {
		if server.hasGtidIdentity() {
			return server.isMySQLGtidAheadOfMasterElection(crash)
		}

		// CurrentGtid fetch from show global variables GTID_CURRENT_POS
		// FailoverIOGtid is fetch at failover from show slave status of the new master
		// If server-id can't be found in FailoverIOGtid can state cascading master failover
		if crash.FailoverIOGtid.GetSeqServerIdNos(server.GetUniversalGtidServerID()) == 0 {
			// testFailoverRejoinTaggedGtidDivergence (regtest/) reads this line as a boundary without the returning server and
			// gives no verdict on the attempt: keep its wording.
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Cascading failover, found empty GTID, forcing full state transfer")
			return true
		}
		if server.CurrentGtid.GetSeqServerIdNos(server.GetUniversalGtidServerID()) > crash.FailoverIOGtid.GetSeqServerIdNos(server.GetUniversalGtidServerID()) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Rejoining node seq %d, master seq %d", server.CurrentGtid.GetSeqServerIdNos(server.GetUniversalGtidServerID()), crash.FailoverIOGtid.GetSeqServerIdNos(server.GetUniversalGtidServerID()))
			return true
		}
		return false
	} else {
		/*ss, errss := server.GetSlaveStatus(server.ReplicationSourceName)
		if errss != nil {
		 return	false
		}*/
		valid, logs, err := dbhelper.HaveExtraEvents(server.Conn, crash.FailoverMasterLogFile, crash.FailoverMasterLogPos)
		cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlDbg, "Failed to  get extra bin log events server %s, %s ", server.URL, err)
		if err != nil {
			return false
		}
		if valid {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "No extra events after file %s, pos %s is equal", crash.FailoverMasterLogFile, crash.FailoverMasterLogPos)
			return true
		}
		return false
	}
}

func (server *ServerMonitor) saveBinlog(crash *Crash) error {
	cluster := server.ClusterGroup
	// Reuse the crash's OWN archive dir (created when the crash became known —
	// option B) so the binlog lands in the same dir as its crash.json; only mint a
	// new one for a crash that has none yet (legacy path).
	backupdir := crash.ArchiveDir
	if backupdir == "" {
		backupdir = cluster.Conf.WorkingDir + "/" + cluster.Name + "/crash-bin-" + time.Now().Format("20060102150405")
		crash.ArchiveDir = backupdir
	}
	staging := cluster.Conf.WorkingDir + "/" + cluster.Name + "-server" + strconv.FormatUint(uint64(server.ServerID), 10) + "-" + crash.FailoverMasterLogFile
	if crash.DeltaCaptureError != "" {
		// the capture failed (lostEventsNotCaptured, WARN0182): a file left at the staging name is
		// part of a capture at most, never archived nor decoded beside a crash that says "not
		// captured"
		os.Remove(staging)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Rejoin old Master %s: lost events not captured, nothing to archive: %s", crash.URL, crash.DeltaCaptureError)
		return errors.New("lost events not captured: " + crash.DeltaCaptureError)
	}
	if _, err := os.Stat(staging); os.IsNotExist(err) && crash.DeltaArchive != "" {
		if _, errArchive := os.Stat(crash.DeltaArchive); errArchive == nil {
			return nil // already archived by this rejoin, before its binlog drop (saveLostEventsBeforeDrop)
		}
	}
	if _, err := os.Stat(staging); err != nil {
		// Nothing was captured (backupBinlog produced no file):
		// do not create an empty archive directory that looks like a backup.
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Rejoin old Master %s: no captured binlog to archive (%s): %s", crash.URL, staging, err)
		return err
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Rejoin old Master %s , backing up lost event to %s", crash.URL, backupdir)
	if err := os.MkdirAll(backupdir, 0777); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Could not create crash archive directory %s: %s", backupdir, err)
		return err
	}
	archived := backupdir + "/" + cluster.Name + "-server" + strconv.FormatUint(uint64(server.ServerID), 10) + "-" + crash.FailoverMasterLogFile
	if err := os.Rename(staging, archived); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Could not archive captured lost events %s: %s", staging, err)
		return err
	}
	crash.DeltaArchive = archived
	// Render the review material next to the archive: what happened and,
	// when reversible, the exact undo (lost-events viewer serves both).
	server.decodeLostEvents(crash, archived)
	// Write the FULL crash metadata INTO the archive dir: the crash-bin dir is the
	// single source of truth for a real crash (event + delta + rejoin outcome).
	// The history is derived by scanning these dirs (LoadFailoverHistory), so one
	// archive = one record — no duplicate failover.<ts>.json, survives restart,
	// pruned as a unit with its binlog.
	if err := crash.Save(backupdir + "/crash.json"); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Could not write crash metadata %s/crash.json: %s", backupdir, err)
	}
	server.purgeCrashBinArchives(3)
	return nil
}

// purgeCrashBinArchives bounds the disk used by crash-bin archives: keep the
// <keep> most recent crash-bin-* directories of this cluster, delete the rest
// (the timestamped name sorts chronologically). Pruning is logged so the
// retention is visible, unlike the former silent recursive wipe.
func (server *ServerMonitor) purgeCrashBinArchives(keep int) {
	cluster := server.ClusterGroup
	clusterdir := cluster.Conf.WorkingDir + "/" + cluster.Name
	entries, err := os.ReadDir(clusterdir)
	if err != nil {
		return
	}
	var archives []string
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "crash-bin-") {
			archives = append(archives, e.Name())
		}
	}
	if len(archives) <= keep {
		return
	}
	sort.Strings(archives)
	for _, name := range archives[:len(archives)-keep] {
		if err := os.RemoveAll(clusterdir + "/" + name); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Could not prune crash archive %s: %s", name, err)
			continue
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Pruned crash archive %s (keeping the %d most recent)", name, keep)
	}
}

// freezeThenCaptureLostEvents captures the diverged old master's binlog tail
// AFTER stopping it from growing. This is the fix for the empty-capture bug:
// the previous code captured from crash.FailoverMasterLogPos while the old
// master was STILL being written. During a split the proxy keeps routing
// writes to whatever it thinks is master — it connects SUPER, so read_only
// does not stop it, and the traffic marker fires every tick — so the divergent
// tail kept growing PAST the one-shot snapshot and the capture came back empty
// (proven on belair: anchor correct, moment ~35s too early). FLUSH TABLES WITH
// READ LOCK is the only thing that blocks even SUPER; take it, confirm the
// binlog position has stopped advancing, THEN capture the whole delta, then
// release so rejoinMasterIncremental can write.
func (server *ServerMonitor) freezeThenCaptureLostEvents(crash *Crash) error {
	cluster := server.ClusterGroup
	froze := false
	if err := server.FreezeWithReadLock(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "WARNING", "Could not freeze %s before lost-events capture (%s) — capturing live, the divergent tail may still be growing", server.URL, err)
	} else {
		froze = true
		server.waitBinlogSettle()
	}
	err := server.backupBinlog(crash)
	if froze {
		server.UnfreezeReadLock()
	}
	return err
}

// waitBinlogSettle blocks until the server's binlog position stops advancing
// (two consecutive identical SHOW MASTER STATUS reads) or a short timeout. It
// is called right after FreezeWithReadLock: FTWRL already waits for in-flight
// writes and blocks new commits, so the position is expected to be stable
// immediately — this poll just CONFIRMS it (and logs the settled anchor) before
// the capture, honoring "confirm its GTID stops advancing, then capture".
func (server *ServerMonitor) waitBinlogSettle() {
	cluster := server.ClusterGroup
	var lastFile string
	var lastPos uint
	stable := 0
	for i := 0; i < 10; i++ {
		ms, _, err := dbhelper.GetMasterStatus(server.Conn, server.DBVersion)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "WARNING", "Could not read master status of %s while waiting for binlog to settle: %s", server.URL, err)
			return
		}
		if ms.File == lastFile && ms.Position == lastPos {
			stable++
			if stable >= 1 {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Binlog of %s settled at %s:%d under read-lock freeze — capturing lost events", server.URL, ms.File, ms.Position)
				return
			}
		} else {
			stable = 0
			lastFile = ms.File
			lastPos = ms.Position
		}
		time.Sleep(300 * time.Millisecond)
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "WARNING", "Binlog of %s still advancing after freeze wait (last %s:%d) — capturing anyway", server.URL, lastFile, lastPos)
}

func (server *ServerMonitor) backupBinlog(crash *Crash) error {
	cluster := server.ClusterGroup
	if _, err := os.Stat(cluster.Conf.WorkingDir); os.IsNotExist(err) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "WorkingDir does not exist %s check param working-directory", cluster.Conf.WorkingDir)
		return server.lostEventsNotCaptured(crash, fmt.Errorf("working directory %s does not exist", cluster.Conf.WorkingDir))
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Backup ahead binlog events of previously failed server %s", server.URL)
	// Clean stale STAGING captures in the working-dir root only. A bootstrap /
	// RESET MASTER restarts the binlog sequence, so an old-generation staging
	// file carries the SAME name as the new capture and must never reach
	// flashback (60a8516ee). The archived copies under <cluster>/crash-bin-*
	// keep that same filename too, but are never replayed automatically — they
	// must SURVIVE: the previous recursive filepath.Walk here silently
	// destroyed every past crash archive on each new capture.
	if entries, errDir := os.ReadDir(cluster.Conf.WorkingDir); errDir == nil {
		prefix := cluster.Name + "-server" + strconv.FormatUint(uint64(server.ServerID), 10) + "-"
		for _, e := range entries {
			if !e.IsDir() && strings.HasPrefix(e.Name(), prefix) {
				os.Remove(cluster.Conf.WorkingDir + "/" + e.Name())
			}
		}
	}
	staging := cluster.Conf.WorkingDir + "/" + cluster.Name + "-server" + strconv.FormatUint(uint64(server.ServerID), 10) + "-" + crash.FailoverMasterLogFile

	// The client first, as before; when it fails (a client older than the server refuses it,
	// #2555), the binary log is read again with the replication protocol, a bounded number of
	// times. A capture that fails every way is recorded in the crash and keeps WARN0182 open.
	err := server.captureLostEventsWithClient(crash)
	if err != nil {
		// the client writes the staging file itself: what it left is no capture (the protocol
		// read writes beside it and renames it into place only once whole)
		os.Remove(staging)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Lost events capture of %s with %s failed: %s -- reading its binary log with the replication protocol instead", server.URL, cluster.GetMysqlBinlogPath(), err)
		clientErr := err
		for attempt := 1; attempt <= lostEventsCaptureReadAttempts; attempt++ {
			perr := server.captureLostEventsWithProtocol(crash, staging)
			if perr == nil {
				err = nil
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Lost events of %s captured with the replication protocol (read %d)", server.URL, attempt)
				break
			}
			err = fmt.Errorf("%s: %v; replication protocol read %d: %v", cluster.GetMysqlBinlogPath(), clientErr, attempt, perr)
			if attempt < lostEventsCaptureReadAttempts {
				time.Sleep(lostEventsCaptureRetryDelay)
			}
		}
	}
	if err != nil {
		return server.lostEventsNotCaptured(crash, err)
	}
	// Validate the artifact by content, not exit code: a capture holding no
	// events past the headers (format description + Start_encryption) is
	// ~300 bytes — it means the old master had nothing after the failover
	// anchor (a legitimate empty delta), whereas a missing file is a failure.
	const binlogHeadersMaxSize = 512
	if st, errStat := os.Stat(staging); errStat != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Lost events capture produced no file %s: %s", staging, errStat)
		return server.lostEventsNotCaptured(crash, fmt.Errorf("the capture produced no file: %w", errStat))
	} else if st.Size() <= binlogHeadersMaxSize {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Lost events capture of %s is empty — no events after failover position %s:%s (nothing to flash back)", server.URL, crash.FailoverMasterLogFile, crash.FailoverMasterLogPos)
	}
	crash.lostEventsCaptured()
	// The verdict on the capture decides the recovery path (WARN0184/0185,
	// flashback gate, viewer) — analyze while the staging file is at hand.
	server.analyzeLostEvents(crash, staging)
	// The delta verdict is computed HERE, at rejoin — after failover already
	// wrote failover.<ts>.json without it. Save the crash back to that same
	// durable record (the latest failover file) so the verdict survives the
	// purge of the volatile cluster.Crashes copy.
	if p := GetLastFailoverFile(cluster.WorkingDir); p != "" {
		crash.Save(p)
	}
	return nil
}

// captureLostEventsWithClient runs mariadb-binlog (mysqlbinlog) --read-from-remote-server --raw on
// the old master from the failover position into the staging file. Its stderr is logged in the
// general module and its last lines are in the error: a refusal names its cause there (#2555).
func (server *ServerMonitor) captureLostEventsWithClient(crash *Crash) error {
	cluster := server.ClusterGroup
	if _, err := os.Stat(cluster.GetMysqlBinlogPath()); os.IsNotExist(err) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "mysqlbinlog does not exist %s check binary path", cluster.GetMysqlBinlogPath())
		return fmt.Errorf("no client %s", cluster.GetMysqlBinlogPath())
	}
	// Replica server-id leased from the pool for the fetch (#1886): the hard-coded 10000
	// collided with the binlog backup copy and the metadata syncer.
	fetchID, release, err := cluster.binlogServerIDPool().Acquire("rejoin-fetch")
	if err != nil {
		return err
	}
	defer release()
	var params []string = make([]string, 0)
	if server.DBVersion.IsMySQLOrPerconaGreater84() {
		params = append(params, "--connection-server-id="+strconv.FormatUint(uint64(fetchID), 10))
	} else {
		params = append(params, "--stop-never-slave-server-id="+strconv.FormatUint(uint64(fetchID), 10))
	}
	params = append(params, "--read-from-remote-server", "--raw", "--user="+cluster.GetRplUser(), "--password="+cluster.GetRplPass(), "--host="+misc.Unbracket(server.Host), "--port="+server.Port, "--result-file="+cluster.Conf.WorkingDir+"/"+cluster.Name+"-server"+strconv.FormatUint(uint64(server.ServerID), 10)+"-", "--start-position="+crash.FailoverMasterLogPos)
	params = append(params, server.GetSSLClientParam("client-binlog")...)
	params = append(params, crash.FailoverMasterLogFile)
	cmdrun := exec.Command(cluster.GetMysqlBinlogPath(), misc.RemoveEmptyString(params)...)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Backup %s %s", cluster.GetMysqlBinlogPath(), strings.ReplaceAll(strings.Join(cmdrun.Args, " "), cluster.GetRplPass(), "XXXX"))

	cmdErrPipe, _ := cmdrun.StderrPipe()
	cmdOutPipe, _ := cmdrun.StdoutPipe()

	if err := cmdrun.Start(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Failed mysqlbinlog command: %s at %s", err, strings.ReplaceAll(cmdrun.String(), cluster.GetRplPass(), "XXXX"))
		return err
	}

	var wg sync.WaitGroup
	wg.Add(2)
	var stderrTail []string
	go func() {
		defer wg.Done()
		stderrTail = server.copyLogsTail(cmdErrPipe, config.ConstLogModGeneral, fixedLogLevel(config.LvlErr), 5)
	}()
	go func() {
		defer wg.Done()
		server.copyLogs(cmdOutPipe, config.ConstLogModTask, config.LvlDbg)
	}()
	wg.Wait()

	if err := cmdrun.Wait(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Failed to backup binlogs of %s,%s", server.URL, err.Error())
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "%s %s", cluster.GetMysqlBinlogPath(), strings.ReplaceAll(strings.Join(cmdrun.Args, " "), cluster.GetRplPass(), "XXXX"))
		if len(stderrTail) > 0 {
			return fmt.Errorf("%w: %s", err, strings.ReplaceAll(strings.Join(stderrTail, " | "), cluster.GetRplPass(), "XXXX"))
		}
		return err
	}
	return nil
}

func (cluster *Cluster) RejoinClone(source *ServerMonitor, dest *ServerMonitor) error {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Rejoining via master clone ")
	if dest.DBVersion.IsMySQL() && dest.DBVersion.Major >= 8 {
		if !dest.HasInstallPlugin("CLONE") {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Installing Clone plugin")
			dest.InstallPlugin("CLONE")
		}
		dest.ExecQueryNoBinLog("set global clone_valid_donor_list = '"+source.Host+":"+source.Port+"'", 5*time.Second)
		dest.ExecQueryNoBinLog("CLONE INSTANCE FROM "+dest.User+"@"+source.Host+":"+source.Port+" identified by '"+dest.Pass+"'", 5*time.Second)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Start slave after dump")
		dest.SetReplicationGTIDSlavePosFromServer(source, LinkByRejoin)
		dest.ReplicationLink().Start(LinkByRejoin)
	} else {
		return errors.New("Version does not support cloning Master")
	}
	return nil
}

func (cluster *Cluster) RejoinFixRelay(slave *ServerMonitor, relay *ServerMonitor) error {
	if cluster.GetTopology() == config.TopoMultiMasterRing || cluster.GetTopology() == config.TopoMultiMasterWsrep {
		return nil
	}
	if cluster.rejoinHeldByBootstrap(slave, "relay fix") {
		return nil
	}
	cluster.SetState("ERR00045", state.State{ErrType: "WARNING", ErrDesc: clusterError["ERR00045"], ErrFrom: "TOPO"})

	if slave.GetReplicationDelay() > cluster.Conf.FailMaxDelay {
		cluster.SetState("ERR00046", state.State{ErrType: "WARNING", ErrDesc: clusterError["ERR00046"], ErrFrom: "TOPO"})
		return nil
	} else {
		ss, err := slave.GetSlaveStatus(slave.ReplicationSourceName)
		if err == nil {
			slave.rejoinSlave(*ss)
		}
	}

	return nil
}

// UseGtid check is replication use gtid
func (server *ServerMonitor) UsedGtidAtElection(crash *Crash) bool {
	cluster := server.ClusterGroup
	/*
		ss, errss := server.GetSlaveStatus(server.ReplicationSourceName)
		if errss != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral,LvlInfo, "Failed to check if server was using GTID %s", errss)
			return false
		}


		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral,LvlInfo, "Rejoin server using GTID %s", ss.UsingGtid.String)
	*/
	if crash.FailoverIOGtid == nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Rejoin server cannot find a saved master election GTID")
		return false
	}
	if len(crash.FailoverIOGtid.GetSeqNos()) > 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Rejoin server found a crash GTID greater than 0 ")
		return true
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Rejoin server can not found a GTID greater than 0 ")
	return false

}

// MarkReseedFailed records a reseed job failure for the reconciliation (#1866): a
// reseed that reported a failure is a failed reseed, even if the empty replica then
// looks like a slave of its master.
func (server *ServerMonitor) MarkReseedFailed(err error) {
	if err == nil {
		return
	}
	server.reseedLastError.Store(err.Error())
	server.reseedFailedAt.Store(time.Now().UnixNano())
}

// ReseedFailedSince answers the error of a reseed failure recorded after since
// (unix-nanos), "" when none.
func (server *ServerMonitor) ReseedFailedSince(since int64) string {
	if at := server.reseedFailedAt.Load(); at > since {
		if e, ok := server.reseedLastError.Load().(string); ok {
			return e
		}
		return "reseed failed"
	}
	return ""
}
