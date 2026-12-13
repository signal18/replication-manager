// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package cluster

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

func (cluster *Cluster) newServerList() error {
	//sva issue to monitor server should not be fatal

	err := cluster.isValidConfig()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlErr, "Failed to validate config: %s", err)
	}
	//cluster.LogModulePrintf(cluster.Conf.Verbose,config.ConstLogModTopology,config.LvlErr, "hello %+v", cluster.Conf.Hosts)
	// Unlocked by a defer: a panic in a server's monitor or config, recovered by Init, must never
	// leave the cluster lock held (every later Lock, SetClusterList at startup first, waits forever).
	func() {
		cluster.Lock()
		defer cluster.Unlock()
		// The old monitors are dropped: release what they hold on the primaries (the event
		// scanner's replica stream and its pool lease, #1886) and the goroutines they run
		// (log tailers and watchers, tunnel), or every rebuild -- config reload, host list
		// change, add server -- leaks one Binlog Dump thread, one id and eight goroutines
		// per server.
		// The new list is built aside and swapped in whole: a reader that does not take the
		// cluster lock (a tag push, an API handler, a job) sees the old list or the new one,
		// never a list with slots not filled yet (a nil dereference stopped
		// replication-manager, dev3 2026-12-11). The old monitors are released first, as before
		// (their pool leases and binlog streams), and stay in the list until the swap.
		cluster.releaseServerMonitors(cluster.Servers)
		servers := make([]*ServerMonitor, len(cluster.hostList))
		// split("")  return len = 1

		if cluster.Conf.Hosts != "" {
			for k, url := range cluster.hostList {
				// Source name will equal to cluster name
				servers[k], _ = cluster.newServerMonitor(url, cluster.GetDbUser(), cluster.GetDbPass(), false, cluster.GetDomain(), cluster.Name)
				servers[k].SetPlacement(k, cluster.Conf.ProvAgents, cluster.Conf.SlapOSDBPartitions, cluster.Conf.SchedulerReceiverPorts)

				if cluster.Conf.Verbose {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "New database monitored: %v", servers[k].URL)
				}

			}
		} else {
			servers = servers[:0]
		}
		cluster.Servers = servers

		cluster.RefreshDatabaseConfigs()
	}()

	// The DB log writer cache is Cluster-scoped and keyed by canonical path
	// (see getDBLogRotatingWriter), not by *ServerMonitor identity, so an
	// ordinary reload -- new *ServerMonitor objects for the same, still
	// monitored hosts -- leaves every still-valid entry alone to be reused.
	// This only closes entries for hosts that actually dropped out of the
	// topology.
	cluster.pruneStaleDBLogWriters()
	return nil
}

// AddChildServers Add child clusters nodes  if they get same  source name
func (cluster *Cluster) AddChildServers() error {

	mychilds := cluster.GetChildClusters()
	for _, c := range mychilds {
		if c.isPostgresCluster() != cluster.isPostgresCluster() {
			// a child of another engine (a CDC feed from PostgreSQL into MariaDB): its servers
			// are never members of this cluster's multi-source topology (a MariaDB server was
			// monitored with the PostgreSQL driver in the source cluster, Suspect forever)
			continue
		}
		for _, sv := range c.Servers {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlDbg, "AddChildServers checking %s of %s ", sv.URL, c.Name)
			if sv.IsSlaveOfReplicationSource(cluster.Conf.MasterConn) {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlDbg, "Inter cluster multi-source check %s IsSlaveOfReplicationSource  %s  ", sv.URL, cluster.Conf.MasterConn)
				if !cluster.HasServer(sv) {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "Inter cluster multi-source  %s add server not yet discovered  %s  ", sv.URL, cluster.Conf.MasterConn)

					// Set child cluster as source cluster name in the last param
					srv, err := cluster.newServerMonitor(sv.Name+":"+sv.Port, sv.ClusterGroup.GetDbUser(), sv.ClusterGroup.GetDbPass(), false, c.GetDomain(), c.Name)
					if err != nil {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlErr, "Inter cluster multi-source %s add server not yet discovered  %s error %s", sv.URL, cluster.Conf.MasterConn, err)

						return err
					}

					// This already handled inside newServerMonitor
					// Will set to Ignore and also will Ignore Read Only to prevent unwanted read-only mode
					// srv.SetPrefered(false)
					// srv.SetIgnored(true)
					// srv.SetIgnoredReadonly(true)

					cluster.Servers = append(cluster.Servers, srv)
					wg := new(sync.WaitGroup)
					wg.Add(1)
					err = cluster.TopologyDiscover(wg)
					if err != nil {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlWarn, "AddChildServers : Fail to discover a topology %s", err)
					}
					wg.Wait()
					return nil
					// leave for next monitor loop to remove the sever if no more link
				}
			}
		}
	}
	for _, sv := range cluster.Servers {
		if sv != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlDbg, "Inter cluster multi-source check drop unlinked server %s source cluster  %s vs this cluster %s  ", sv.URL, sv.GetSourceClusterName(), cluster.Name)
			src := sv.GetSourceClusterName()
			crossEngine := false
			if c, ok := mychilds[src]; ok && c.isPostgresCluster() != cluster.isPostgresCluster() {
				crossEngine = true // added before cross-engine children were left out
			}
			if src != cluster.Name && (crossEngine || !sv.IsSlaveOfReplicationSource(cluster.Conf.MasterConn)) {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "Inter cluster multi-source %s drop unlinked server %s  ", sv.URL, cluster.Conf.MasterConn)
				cluster.RemoveServerFromIndex(cluster.GetServerIndice(sv))
			}
		}
	}
	return nil
	// End  child clusters  same multi source server discorvery
}

// pingServers checks the database servers through their subscriptions (monitor_subscription.go),
// ignored servers first so that their replication position gets oldest, one goroutine per server,
// each waited for at most its deadline. A server still checking past it is not waited for and
// counts no failure (ServerMonitor.CheckLate): only a failed connect does.
func (cluster *Cluster) pingServers() {
	subs := cluster.subscriptionsSnapshot(subscriptionHasPrefix(subscriptionServerPrefix))
	var ignored, others []*monitorSubscription
	for _, s := range subs {
		if srv, ok := s.config().Monitor.(*ServerMonitor); ok && srv.IsIgnored() {
			ignored = append(ignored, s)
		} else {
			others = append(others, s)
		}
	}
	waitSubscriptionRuns(cluster.startDueSubscriptions(ignored, time.Now(), nil))
	waitSubscriptionRuns(cluster.startDueSubscriptions(others, time.Now(), nil))
}

// Start of topology detection
// Create a connection to each host and build list of slaves.
func (cluster *Cluster) TopologyDiscover(wcg *sync.WaitGroup) error {
	defer cluster.LogPanicToFile("cluster")
	defer wcg.Done()
	// the members subscribe (servers, proxies, apps), a cluster without database servers (apps
	// only) included; then the servers are checked through their subscriptions without the
	// cluster lock: no lock is held across a ping
	cluster.syncMonitorSubscriptions()
	if cluster.Conf.Hosts == "" {
		return errors.New("Can not discover empty cluster")
	}
	cluster.pingServers()

	cluster.Lock()
	defer cluster.Unlock()

	//	cluster.pingServerList()
	if cluster.StateMachine.IsInFailover() {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "In Failover skip topology detection")
		return errors.New("In Failover skip topology detection")
	}

	if cluster.HasAllDbUp() {
		// A crash record whose server is still broken (diverged old master in
		// SlaveErr) must SURVIVE: it carries the FailoverIOGtid recovery anchor
		// and the lost-events verdict. A SlaveErr server is "up" (connected)
		// for HasAllDbUp, so without this guard the record was purged exactly
		// when the operator needed it.
		if len(cluster.Crashes) > 0 && cluster.HasNoDbUnconnected() && !cluster.hasUnresolvedCrash() {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlDbg, "Purging crashes, all databses nodes up")
			cluster.Crashes = nil
			cluster.Save()
		}
	}
	cluster.assertLostEventsStates()
	cluster.reconcileDeferredRejoinReseeds()
	cluster.assertRejoinResultStates()
	cluster.assertReseedProgressStates()
	if cluster.Conf.Arbitration {
		if !cluster.IsActive() {
			cluster.SetState("ERR00105", state.State{ErrType: "ERROR", ErrDesc: clusterError["ERR00105"], ErrFrom: "ARB"})
		}
		if cluster.IsSplitBrain {
			cluster.SetState("WARN0079", state.State{ErrType: "WARNING", ErrDesc: clusterError["WARN0079"], ErrFrom: "ARB"})
		}
		if cluster.IsLostMajority {
			cluster.SetState("WARN0080", state.State{ErrType: "WARNING", ErrDesc: clusterError["WARN0080"], ErrFrom: "ARB"})
		}
		if cluster.IsFailedArbitrator {
			cluster.SetState("WARN0090", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0090"], cluster.Conf.ArbitratorAddress), ErrFrom: "ARB"})
		}
		if cluster.Conf.GitUrl == "" {
			cluster.SetState("WARN0176", state.State{ErrType: "WARNING", ErrDesc: clusterError["WARN0176"], ErrFrom: "ARB"})
		}
	}

	// Check topology Cluster all servers down
	cluster.IsDown = cluster.AllServersFailed()
	// the GUI greys out rotate-passwords with the reason (#2042)
	if err := cluster.CanRotatePasswords(); err != nil {
		cluster.RotatePasswordsRefusal.Store(err.Error())
	} else {
		cluster.RotatePasswordsRefusal.Store("")
	}
	cluster.Credentials.Store(cluster.GetCredentialsInfo())

	// If only one server is present, force runtime active-passive topology and
	// promote that server as the designated master.
	if len(cluster.Servers) == 1 {
		cluster.Topology = cluster.activePassiveTopology()
		// Only a REACHABLE lone server is designated: an unreachable one (not provisioned
		// yet, failed) stayed "Master" and the discovery answered "already has a
		// master/slave setup" to the provisioning of a cluster created through the API
		// (tamarin, 2026-10-07): no master is the truth until the server answers.
		if cluster.GetMaster() == nil && cluster.Servers[0] != nil && !cluster.Servers[0].IsDown() && cluster.Servers[0].State != stateFailed {
			cluster.master = cluster.Servers[0]
			cluster.vmaster = cluster.Servers[0]
			cluster.master.SetMaster()
		}
		if cluster.GetMaster() == nil {
			return errors.New("the only server of the cluster is unreachable")
		}
		// the lone server is the master: a read-only default left by a restart under
		// force-slave-readonly would refuse every write forever (the PostgreSQL primary of
		// pg-active-passive after its rolling restart, 2026-10-07), like the multi-server
		// path's "disable read only as last non slave"
		if m := cluster.GetMaster(); m != nil && cluster.IsActive() && m.IsReadOnly() && !m.IsDown() {
			if err := m.SetReadWrite(); err == nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "Server %s disable read only as single server master", m.URL)
			}
		}
		return nil
	}

	// Wait for at least one full monitoring pass so every server's IsSlave
	// reflects a real Refresh() rather than its zero-value default, otherwise
	// a preferred master that is actually a slave but hasn't been refreshed
	// yet can be mistakenly elected as vmaster on the very first tick.
	if !cluster.runOnceAfterTopology && cluster.GetMaster() == nil && cluster.HasConfigTopoActivePassive() {
		prefMaster := cluster.getOnePreferedMaster()
		if prefMaster != nil && !prefMaster.IsSlave {
			cluster.vmaster = prefMaster
		} else {
			for _, sv := range cluster.Servers {
				if sv == nil {
					continue
				}

				if sv.IsRunning() && !sv.IsSlave {
					cluster.vmaster = sv
					break
				}
			}
		}

		if cluster.vmaster != nil {
			cluster.master = cluster.vmaster
			cluster.master.SetMaster()
		}
	}

	// Check topology Cluster is down
	cluster.TopologyClusterDown()
	cluster.CheckSameServerID()

	// Spider shard discover
	if cluster.Conf.Spider {
		cluster.SpiderShardsDiscovery()
	}

	// Reset slaves list
	cluster.slaves = nil
	for _, sv := range cluster.Servers {
		// Failed Do not ignore suspect or topology will change to fast
		if sv.IsFailed() {
			continue
		}
		// Check for log slave updates
		if lsu, ok := sv.Variables.CheckAndGet("LOG_SLAVE_UPDATES"); ok && lsu == "ON" {
			add := true
			for _, lsv := range cluster.LogSlaveServers {
				if lsv == sv.URL {
					add = false
				}
			}

			if add {
				cluster.LogSlaveServers = append(cluster.LogSlaveServers, sv.URL)
			}
		}

		// if server is a slave or wsrep primary or group replication slave
		if sv.IsSlave || sv.IsWsrepPrimary || sv.IsGroupReplicationSlave {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlDbg, "Server %s is configured as a slave", sv.URL)
			cluster.slaves = append(cluster.slaves, sv)
		} else { // not slave
			if sv.IsGroupReplicationMaster {
				// If server is group replication master
				cluster.master = sv
				cluster.vmaster = sv
				cluster.master.SetMaster()
				if cluster.master.IsReadOnly() {
					cluster.master.SetReadWrite()
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "Group replication server %s disable read only ", cluster.master.URL)
				}
			} else if sv.BinlogDumpThreads == 0 && sv.State != stateMaster {
				// No slave and no binlog dump threads
				sv.hintedBinlogDumpThreads = 0
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlDbg, "Server %s has no slaves ", sv.URL)
			} else if cluster.GetMaster() == nil && sv.State != stateMaster {
				// No master known and this server was never armed: its binlog dump threads are no
				// replica (replication-manager's own binlog readers, a CDC, a backup tool open them
				// on any server, #2508). The master is the server every replica of the cluster
				// replicates from (masterFromReplicas, after this loop); the count is a hint.
				cluster.hintDumpThreadsWithoutMaster(sv)
			} else {
				// Server has binlog dump threads or is master
				master := cluster.GetMaster()

				// If master-slave topology and server is not the master (split brain)
				if cluster.IsActive() && master != nil && cluster.IsTopologyMasterSlave() && sv.URL != master.URL {
					// Extra master after a split brain (our cluster.master differs from a
					// non-slave others follow). Who's the REAL master? Not our own
					// pointer (this node may have sat out the split as the minority and
					// frozen a stale master) and not local topology alone (ambiguous
					// when slaves stayed on BOTH sides — two nodes then look like
					// masters). Ask the arbitration PEER (the winner), which holds the
					// authoritative election result in its crash. Cluster-scoped: a
					// single-repman / no-peer cluster gets "" back and falls through to
					// the local heuristic. Only reached under TopoMasterSlave + IsActive
					// (guarded above); multi-master keeps its multiple masters untouched.
					cluster.SetState("ERR00063", state.State{ErrType: "ERROR", ErrDesc: clusterError["ERR00063"], ErrFrom: "TOPO"})
					var real *ServerMonitor
					if realURL, ferr := cluster.fetchMasterFromPeer(); ferr == nil && realURL != "" {
						real = cluster.GetServerFromURL(realURL)
						if real != nil {
							cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "Peer designates real master %s after split-brain", real.URL)
						}
					} else if ferr != nil {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlDbg, "Could not fetch real master from peer after split-brain (%s), falling back to local", ferr)
					}
					// Fallback (no peer / unreachable): if our own pointer is now a slave
					// it is stale, so the local non-slave is the real master. Never demote
					// the live master here.
					if real == nil && master.IsSlave {
						real = sv
					}
					if real != nil && real.URL != cluster.master.URL {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "Re-designating real master %s after split-brain (was stale %s)", real.URL, cluster.master.URL)
						cluster.master = real
						cluster.master.SetMaster()
						if cluster.master.IsReadOnly() && !cluster.master.IsRelay {
							cluster.master.SetReadWrite()
						}
					}
					// Extra master after a split brain: raise ERR00063 and reach the ONE
					// unified rejoin (RejoinMaster) — this is how the COLOCATED old master,
					// which never gets a Failed->up edge on the minority (it stayed
					// reachable), enters recovery. No verdict selection or age gate here:
					// RejoinMaster owns the crash source (local, or fetched from the peer)
					// and is ONE-SHOT via finishRejoin — after the first attempt the crash
					// sits in history with a result, rejoinAlreadyAttempted returns true,
					// and this per-tick call becomes a no-op until an explicit re-arm. That
					// terminator (not an age cap) is what stops the 2021 rolling-restart
					// false-positive AND the 2026-07 loop.
					extra := sv
					if m := cluster.GetMaster(); m != nil && extra.URL != m.URL && !extra.IsFailed() &&
						!cluster.IsSplitBrain && !cluster.StateMachine.IsInFailover() && cluster.Conf.Autorejoin {
						cluster.SetState("ERR00063", state.State{ErrType: "ERROR", ErrDesc: clusterError["ERR00063"], ErrFrom: "TOPO"})
						// Spawn async like every other rejoin edge (srv.go, crash.go): a
						// rejoin may run a multi-hour reseed and must never block the monitor
						// tick. rejoinInProgress makes the per-tick spawn safe; finishRejoin
						// makes it one-shot. This was the last synchronous rejoin caller.
						go extra.ReplicationLink().Rejoin()
					}
				} else if !cluster.IsFailedArbitrator && !cluster.IsActive() {
					// STANDBY (GH-1847): its view can lag the active's by seconds (a demoted
					// master, a replica mid-repair, both looked like the "last non slave" on
					// preprod). A standby never re-designates a master from its own view and
					// never opens one to writes: it keeps its last-known master, takes the
					// local candidate only when it knows none, and rediscovers as active.
					cluster.standbyDesignateMaster(sv)
				} else if !cluster.IsFailedArbitrator {
					// Minority fail-safe: a node that cannot confirm authority via the
					// arbitrator (IsFailedArbitrator) must NOT rediscover / re-designate
					// the master from its own untrusted view — it holds its last-known
					// topology and does nothing. Only the trusted majority rediscovers.
					// Either no other master or multi-master topology
					if cluster.master != sv {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "Server %s was set master as last non slave", sv.URL)
					}
					if len(cluster.Servers) == 1 {
						cluster.Topology = cluster.activePassiveTopology()
					}

					cluster.master = sv
					cluster.master.SetMaster()

					// Set master when master reconnect after become suspect
					if cluster.master == sv && cluster.master.State == stateSuspect {
						cluster.master.SetMaster()
					}

					if cluster.master.IsReadOnly() && !cluster.master.IsRelay {
						cluster.master.SetReadWrite()
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "Server %s disable read only as last non slave", cluster.master.URL)
					}
				}
			}

		} // end not slave
	} //end loop all servers

	// If no cluster.slaves are detected, generate an error
	if len(cluster.slaves) == 0 && cluster.GetTopology() != config.TopoMultiMasterWsrep && cluster.GetTopology() != config.TopoMultiMasterGrouprep && !cluster.IsTopologyActivePassive() {
		cluster.SetState("ERR00010", state.State{ErrType: "ERROR", ErrDesc: clusterError["ERR00010"], ErrFrom: "TOPO"})
	} else if cluster.GetMaster() == nil && len(cluster.slaves) > 0 && cluster.armsMasterFromReplicas() && !cluster.IsFailedArbitrator {
		// No master known: the master is the server every replica of the cluster replicates from,
		// directly or through an intermediate replica, never a server for its binlog dump threads
		// (#2508, cluster_topo_arming.go). It runs from the first pass after a start once every
		// server's check of that pass is done: a check still running leaves its server's replication
		// unread, and a replica read as a standalone server would leave a subset of the replicas to
		// designate their intermediate replica.
		// NOT on the isolated MINORITY (gate on !IsFailedArbitrator, NOT !IsSplitBrain which is true on both
		// sides and would block the majority too): on the minority cluster.master is nil (the minority
		// fail-safe detached it), and the surviving slave may already have been re-pointed to the majority's
		// promoted master over an app-level cut — inferring a master from that here re-promotes it on the
		// minority (it has no authority to). Hold master=nil until it can confirm authority again.
		if cluster.runOnceAfterTopology && cluster.serverCheckInFlight() {
			// the inference waits for the next pass: the conflict it named stays open meanwhile
			cluster.StateMachine.PreserveState("ERR00147")
		} else if m, conflict := cluster.masterFromReplicas(); m != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "Server %s was set master: every replica of the cluster replicates from it", m.URL)
			cluster.master = m
			cluster.master.SetMaster()
		} else if len(conflict) > 1 {
			// the replicas lead to different servers: no master, the conflict named (#2544)
			cluster.SetState("ERR00147", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00147"], replicaRootsText(conflict)), ErrFrom: "TOPO"})
		}
	}
	// A standby's master back from Suspect once it answers and every replica still replicates from it:
	// the re-arm the active's last-non-slave branch above does at every pass (#2544).
	cluster.standbyRearmMaster()
	// No master known and no replica to prove one: the master the arbitration peer elected in its last
	// failover or switchover, once the servers agree (a restart after the peer failed over alone, #2538,
	// cluster_topo_peer_election.go).
	cluster.setMasterFromPeerElection()

	hasRelay := false
	hasCycling := false

	if len(cluster.Servers) == 2 {
		sv := cluster.Servers[0]
		hasCycling = sv.HasCycling()
	}

	// Check that all slave servers have the same master and conformity.
	if !cluster.Conf.MultiMaster && !cluster.Conf.Spider {
		for _, sl := range cluster.slaves {
			if !sl.IsMaxscale && !sl.IsFailed() {
				sl.CheckSlaveSettings()
				sl.CheckSlaveSameMasterGrants()
				if sl.HasCycling() {
					hasCycling = true
					if len(cluster.Servers) == 2 {
						cluster.SetState("ERR00011", state.State{ErrType: "WARNING", ErrDesc: clusterError["ERR00011"], ErrFrom: "TOPO", ServerUrl: sl.URL})
						cluster.Topology = config.TopoMultiMaster
					} else if len(cluster.Servers) > 2 {
						// Prevent Multi Master Ring for unsafe environment
						if len(cluster.LogSlaveServers) > 1 || cluster.Conf.MultiMasterRingUnsafe {
							cluster.Topology = config.TopoMultiMasterRing
						}

						if cluster.Conf.MultiMasterRing && cluster.GetMaster() == nil {
							cluster.vmaster = sl
						}
					}

					//broken replication ring
				} else if cluster.Conf.MultiMasterRing {
					//setting a virtual master if none
					cluster.SetState("ERR00048", state.State{ErrType: "WARNING", ErrDesc: clusterError["ERR00048"], ErrFrom: "TOPO"})
					cluster.master = cluster.GetFailedServer()
				}
			}

			// A relay is a master fed from outside the cluster, never a replica: a replica
			// with replicas under it is an intermediate replica (intended with
			// replication-multi-tier-slave, a misplaced replica otherwise, ERR00064 on it).
			if !sl.IsMaxscale && sl.IsRelay {
				sl.IsRelay = false
			}
			//Tag has relay
			if sl.IsRelay || (!cluster.Conf.MultiMaster && sl.IsSlave && sl.HasSlaves(cluster.slaves)) {
				hasRelay = true
			}
		}
	}

	// If no relay and no cycle are detected, infer master-slave unless
	// active-passive was configured explicitly.
	if !hasRelay && !hasCycling && !cluster.HasConfigTopoActivePassive() {
		switch target := cluster.GetTopologyTarget(); target {
		case config.TopoMultiMasterWsrep, config.TopoMultiMasterGrouprep, config.TopoColumnstore:
			// Galera and group replication are never inferred from the replication
			// threads: the declaration is their only source. Capped to master-slave here
			// since 37cd7156e (v3.1.7, the declared topology only applied when unknown):
			// every wsrep code path was dead (regression from v3.0.33, dev3 galera-sst
			// 2026-10-10).
			// ColumnStore servers replicate like a master-slave, the target names them (#2021).
			cluster.Topology = target
		default:
			cluster.Topology = config.TopoMasterSlave
			if pgTopology := cluster.postgresReplicationTopology(); pgTopology != "" {
				cluster.Topology = pgTopology
			}
		}
	}

	if cluster.GetTopology() == config.TopoMultiMaster || cluster.GetTopology() == config.TopoMultiMasterWsrep || cluster.GetTopology() == config.TopoMultiMasterGrouprep {
		srw := 0
		for _, s := range cluster.Servers {
			if s.IsReadWrite() {
				srw++
			}

			_, err := s.GetSlaveStatus(s.ReplicationSourceName)
			if err != nil {
				if cluster.Topology == config.TopoMultiMaster {
					cluster.Topology = config.TopoMasterSlave
				}
			}
		}
		if srw > 1 && cluster.Topology == config.TopoMultiMaster {
			cluster.SetState("WARN0003", state.State{ErrType: "WARNING", ErrDesc: "RW server count > 1 in multi-master mode. set read_only=1 in cnf is a must have, choosing prefered master", ErrFrom: "TOPO"})
		}
		sro := 0
		for _, s := range cluster.Servers {
			if s.IsReadOnly() {
				sro++
			}
		}
		if sro > 1 && cluster.GetTopology() != config.TopoMultiMasterGrouprep && cluster.GetTopology() != config.TopoMultiMasterWsrep {
			cluster.SetState("WARN0004", state.State{ErrType: "WARNING", ErrDesc: "RO server count > 1 in 2 node multi-master mode.  switching to preferred master.", ErrFrom: "TOPO"})
			server := cluster.getOnePreferedMaster()
			if server != nil {
				server.SetReadWrite()
			} else {
				cluster.SetState("WARN0006", state.State{ErrType: "WARNING", ErrDesc: "Multi-master need a preferred master.", ErrFrom: "TOPO"})
			}
		}
		if sro == len(cluster.Servers) && cluster.GetTopology() == config.TopoMultiMasterWsrep {
			if cluster.GetMaster() == nil {
				cluster.SetState("WARN0006", state.State{ErrType: "WARNING", ErrDesc: "Wsrep cluster need a leader electing one", ErrFrom: "TOPO"})
				server := cluster.getOnePreferedMaster()
				if server != nil {
					server.ClusterGroup.vmaster = server
					server.SetReadWrite()
				}
			} // no master
		} // end RO servers = number of nodes and galera
	}

	if cluster.slaves != nil && !cluster.Conf.MultiMasterGrouprep {
		// NOT on the isolated MINORITY — gate on !IsFailedArbitrator, NOT !IsSplitBrain.
		// IsFailedArbitrator is minority-only; IsSplitBrain is true on BOTH sides, so
		// !IsSplitBrain also blocks the MAJORITY's master inference during the split — which
		// regressed the DR: right after the majority fails over to db2, db2 is still
		// momentarily replicating (the app-level cut never stopped the wire), so without this
		// inference re-establishing db2 the 271/306 reconciliation reverts the just-completed
		// failover (db2 -> re-crown db1). The majority MUST keep re-inferring its master
		// (FindMasterByReplicationServerID etc.) through the split to hold its election. Only
		// the minority skips it — it has no authority to promote and cluster.master is nil
		// there. Covers all the master-autodetect SetMaster sites in this block.
		if len(cluster.slaves) > 0 && !cluster.IsFailedArbitrator {
			// Depending if we are doing a failover or a switchover, we will find the master in the list of
			// failed hosts or unconnected hosts.
			// First of all, get a server id from the cluster.slaves slice, they should be all the same
			sid := cluster.GetReplicationMasterServerID()

			// This is just the same with old logic, but only split the loop into two parts
			// Find master from SID first
			found := cluster.FindMasterByReplicationServerID(sid)

			// If master is not found and topology is multi-master, find it in the list of servers
			if !found && (cluster.Topology == config.TopoMultiMaster || cluster.GetTopology() == config.TopoMultiMasterWsrep || cluster.GetTopology() == config.TopoMultiMasterGrouprep) {
				for _, s := range cluster.Servers {
					if s.IsIgnored() {
						continue
					}

					if !s.IsDown() && s.IsReadWrite() {
						if cluster.Topology == config.TopoMultiMaster {
							cluster.master = s
							cluster.master.SetMaster()
							found = true
						} else if cluster.GetMaster() == nil {
							if (cluster.GetTopology() == config.TopoMultiMasterWsrep && s.HasWsrepPrimary()) || cluster.GetTopology() == config.TopoMultiMasterGrouprep {
								cluster.master = s
								cluster.vmaster = s
								cluster.master.SetMaster()
								found = true
							}
						}
					}

					if found {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "Server %s was autodetected as a master", s.URL)
						break
					}
				}
			}

			// If master is not initialized, find it in the failed hosts list
			if cluster.master == nil {
				cluster.FailedMasterDiscovery()
			}
		}
	}

	// Final check if master has been found
	if cluster.master == nil {
		// could not detect master
		if cluster.GetMaster() == nil {
			cluster.SetState("ERR00012", state.State{ErrType: "ERROR", ErrDesc: clusterError["ERR00012"], ErrFrom: "TOPO"})
		}
	} else {
		cluster.master.HaveHealthyReplica = false
		// End of autodetection code
		if !cluster.master.IsDown() {
			cluster.master.CheckMasterSettings()
		}
		// Replication checks
		if cluster.Topology != config.TopoMultiMaster {
			for _, sl := range cluster.slaves {
				if !sl.IsRelay {
					// if cluster.Conf.LogLevel > 2 {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlDbg, "Checking if server %s is a slave of server %s", sl.Host, cluster.master.Host)
					// }
					replMaster, _ := cluster.GetMasterFromReplication(sl)

					if replMaster != nil && replMaster.Id != cluster.master.Id && cluster.master.Id != sl.Id && !cluster.Conf.MultiTierSlave {
						cluster.SetState("ERR00064", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(clusterError["ERR00064"], sl.URL, cluster.master.URL, replMaster.URL), ErrFrom: "TOPO", ServerUrl: sl.URL})

						if cluster.Conf.ReplicationNoRelay && cluster.Status == ConstMonitorActif {
							cluster.RejoinFixRelay(sl, cluster.master)
						}

					}

				}
				if sl.GetReplicationDelay() <= cluster.Conf.FailMaxDelay && sl.IsSQLThreadRunning() && !sl.IsIgnored() {
					//If one slave has replication under delay
					cluster.master.HaveHealthyReplica = true
				}

			}
		}
		// State also check in failover_check false positive
		// Suppress while the master failure is simulated: we deliberately declared
		// the master dead, so "slaves still replicating" is not a false positive here.
		if cluster.master.IsFailed() && cluster.slaves.HasAllSlavesRunning() && !cluster.IsMasterFailureSimulated() {
			cluster.SetState("ERR00016", state.State{
				ErrType:   "ERROR",
				ErrDesc:   clusterError["ERR00016"],
				ErrFrom:   "NET",
				ServerUrl: cluster.master.URL,
			})
		}

	}

	if cluster.Topology == config.TopoUnknown {
		cluster.Topology = cluster.GetTopologyFromConf()
	}

	// The discovered topology differs from the declared target: an ERROR state until the
	// operator bootstraps replication, rejoins a server or changes the target (the state
	// itself gates nothing)
	if cluster.HasDiscoverTopologyMismatchTarget() {
		cluster.SetState("ERR00092", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(clusterError["ERR00092"], cluster.Name, cluster.Topology, cluster.Conf.TopologyTarget), ErrFrom: "TOPO"})
	}

	// Remove read_only from the discovered master outside master-slave, but keep
	// active-passive writable state under explicit topology handling.
	mst := cluster.GetMaster()
	if cluster.IsDiscovered() && mst != nil && mst.IsReadOnly() && !mst.IsMaintenance && !cluster.IsTopologyMasterSlave() && !cluster.HasConfigTopoActivePassive() {
		mst.SetReadWrite()
	}

	// Remove Virtual Master from Master-Slave Topology
	if cluster.IsTopologyMasterSlave() && cluster.master != nil && cluster.vmaster != nil {
		cluster.vmaster.IsVirtualMaster = false
		cluster.vmaster = nil
	}

	// Set staging server from config if not yet set and staging mode is on
	if cluster.Conf.TopologyStaging && cluster.StagingServer == nil {
		// Get staging server from config
		staging := cluster.GetStagingServerFromConfig()

		// Check if staging server is valid and standalone
		if staging != nil && staging.IsStandAlone() {
			cluster.SetStagingServer(staging)
		}
	}

	if cluster.StateMachine.CanMonitor() {
		return nil
	}
	return errors.New("Error found in State Machine Engine")
}

// AllServersDown track state of unvailable cluster
func (cluster *Cluster) AllServersFailed() bool {
	for _, s := range cluster.Servers {
		if !s.IsFailed() {
			return false
		}
	}
	//"ERR00077": "All databases state down",
	cluster.SetState("ERR00077", state.State{ErrType: "ERROR", ErrDesc: clusterError["ERR00077"], ErrFrom: "TOPO"})
	return true
}

// aliveSlaves lists the replicas still answering (or only suspected), the ignored ones left out.
func (cluster *Cluster) aliveSlaves() []*ServerMonitor {
	var alive []*ServerMonitor
	for _, s := range cluster.slaves {
		if s.State != stateFailed && s.State != stateErrorAuth && !s.IsIgnored() {
			alive = append(alive, s)
		}
	}
	return alive
}

// TopologyClusterDown track state of unvailable cluster
func (cluster *Cluster) TopologyClusterDown() bool {
	// search for all cluster down
	master := cluster.GetMaster()
	if master == nil || master.State == stateFailed {
		alive := cluster.aliveSlaves()
		if len(alive) == 0 {
			if cluster.IsDiscovered() {
				if cluster.master != nil {
					if !cluster.keepsGaleraLastNodeSeen() {
						cluster.lastmaster = cluster.master
					}
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "Backing up last seen master: %s for safe failover restart", cluster.lastmaster.URL)
					cluster.Save() // lastMaster in clusterstate.json: a full Galera start bootstraps it

					if !cluster.Conf.FailRestartUnsafe {
						// forget the master if safe mode
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "Forget the leader as no more slave and failover unsafe is disable: %s ", cluster.master.URL)
						cluster.master = nil
					}
				}
			}
			cluster.SetState("ERR00021", state.State{ErrType: "ERROR", ErrDesc: clusterError["ERR00021"], ErrFrom: "TOPO"})
			if cluster.galeraLastNodeUnknown.Load() {
				cluster.SetState("WARN0317", state.State{ErrType: "WARNING", ErrDesc: clusterError["WARN0317"], ErrFrom: "TOPO"})
			}
			cluster.IsClusterDown = true
			return true
		}
		cluster.trackGaleraLastNodeSeen(alive)
		cluster.IsClusterDown = false
	} else {
		cluster.trackGaleraLastNodeSeen(nil)
	}
	cluster.IsDown = false
	return false
}

func (cluster *Cluster) PrintTopology() {
	for k, v := range cluster.Servers {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "Server [%d] %s %s %s", k, v.URL, v.State, v.PrevState)
	}
}

// CountFailed Count number of failed node
func (cluster *Cluster) CountFailed(s []*ServerMonitor) int {
	failed := 0
	for _, server := range cluster.Servers {
		if server.State == stateFailed || server.State == stateErrorAuth {
			failed = failed + 1
		}
	}
	return failed
}

// LostMajority should be call in case of splitbrain to set maintenance mode
func (cluster *Cluster) LostMajority() bool {
	failed := cluster.CountFailed(cluster.Servers)
	alive := len(cluster.Servers) - failed
	if alive > len(cluster.Servers)/2 {
		return false
	} else {
		return true
	}

}

func (cluster *Cluster) FailedMasterDiscovery() {

	// Slave master_host variable must point to failed master
	if len(cluster.slaves) == 0 {
		return
	}

	smh := cluster.slaves[0].GetReplicationMasterHost()
	for _, s := range cluster.Servers {
		if s.State == stateFailed || s.State == stateErrorAuth {
			if (s.Host == smh || s.IP == smh) && s.Port == cluster.slaves[0].GetReplicationMasterPort() {
				if cluster.Conf.FailRestartUnsafe || cluster.MultipleSlavesUp(s) {
					cluster.master = s
					cluster.master.SetPrevState(stateMaster)
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "Assuming failed server %s was a master", s.URL)
				}
				break
			}
		}
	}
}

func (cluster *Cluster) MultipleSlavesUp(candidate *ServerMonitor) bool {
	ct := 0
	for _, s := range cluster.slaves {

		if !s.IsDown() && (candidate.Host == s.GetReplicationMasterHost() || candidate.IP == s.GetReplicationMasterHost()) && candidate.Port == s.GetReplicationMasterPort() {
			ct++
		}
	}
	return ct > 0
}

func (cluster *Cluster) CheckSlavesReplicationsPurge() {
	// A standby never purges binlogs (GH-1847): PURGE BINARY LOGS is the active's decision,
	// taken from ITS view of every replica's position.
	if !cluster.IsActive() {
		return
	}
	if cluster.IsInFailover() {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "Cancel checking replication, cluster is in failover")
		return
	}
	if !cluster.Conf.ForceBinlogPurge {
		// cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "Purge binlog not enabled")
		return
	}

	connected := 0
	binInt := 0
	oldest := ""
	for _, sl := range cluster.slaves {
		if cluster.IsInFailover() {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "Cancel checking replication, cluster is in failover")
			return
		}
		// Counting if slave is sync or late but not error
		if sl.State == stateSlave || sl.State == stateSlaveLate {
			connected++
		}

		if sl.SlaveStatus == nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlDbg, "Cancel checking replication, slave status is missing due to master change")
			return
		}

		parts := strings.Split(sl.SlaveStatus.MasterLogFile.String, ".")
		curInt, err := strconv.Atoi(parts[len(parts)-1])
		if err != nil {
			// Create state when master log file is not found or incorrect
			cluster.SetState("WARN0109", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0109"], sl.Host+":"+sl.Port, sl.SlaveStatus.MasterLogFile.String, err.Error()), ErrFrom: "PURGE"})
		}
		if curInt > 0 && (binInt == 0 || curInt < binInt) {
			binInt = curInt
			oldest = sl.SlaveStatus.MasterLogFile.String
		}
	}

	if cluster.SlavesConnected != connected {
		cluster.SetSlavesConnected(connected)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlInfo, "Connected slaves : %d\n", connected)
	}

	if oldest != "" && cluster.SlavesOldestMasterFile.Suffix != binInt {
		cluster.SetSlavesOldestMasterFile(oldest)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPurge, config.LvlInfo, "Oldest master log used for all slaves : %s\n", oldest)
	}
}

func (cluster *Cluster) BootstrapTopology(topology string) error {
	// the PostgreSQL replication topologies are exclusive of each other and of active-passive
	cluster.Conf.MasterSlavePgStream = false
	cluster.Conf.MasterSlavePgLogical = false
	switch topology {
	case config.TopoMasterSlavePgStream, config.TopoMasterSlavePgLog:
		// PostgreSQL: WAL streaming (physical standbys) or logical replication
		cluster.SetMultiMasterRing(false)
		cluster.SetMultiTierSlave(false)
		cluster.SetForceSlaveNoGtid(false)
		cluster.SetMultiMaster(false)
		cluster.SetBinlogServer(false)
		cluster.SetMultiMasterWsrep(false)
		cluster.SetMultiMasterGroupRep(false)
		cluster.SetActivePassive(false)
		cluster.Conf.MasterSlavePgStream = topology == config.TopoMasterSlavePgStream
		cluster.Conf.MasterSlavePgLogical = topology == config.TopoMasterSlavePgLog
	case "active-passive":
		cluster.SetMultiMasterRing(false)
		cluster.SetMultiTierSlave(false)
		cluster.SetForceSlaveNoGtid(false)
		cluster.SetMultiMaster(false)
		cluster.SetBinlogServer(false)
		cluster.SetMultiMasterWsrep(false)
		cluster.SetMultiMasterGroupRep(false)
		cluster.SetActivePassive(true)
	case config.TopoColumnstore:
		// ColumnStore servers, each UM and PM, as a master-slave whose configuration
		// carries the mcs tag (#2021)
		cluster.SetMultiMasterRing(false)
		cluster.SetMultiTierSlave(false)
		cluster.SetForceSlaveNoGtid(false)
		cluster.SetMultiMaster(false)
		cluster.SetBinlogServer(false)
		cluster.SetMultiMasterWsrep(false)
		cluster.SetMultiMasterGroupRep(false)
		cluster.SetActivePassive(false)
		cluster.SetTopologyTarget(topology)
		cluster.addColumnstoreTag()
		cluster.raiseColumnstoreDBU()
		cluster.disableColumnstoreDynamic()
	case "master-slave":
		cluster.SetActivePassive(false)
		cluster.SetMultiMasterRing(false)
		cluster.SetMultiTierSlave(false)
		cluster.SetForceSlaveNoGtid(false)
		cluster.SetMultiMaster(false)
		cluster.SetBinlogServer(false)
		cluster.SetMultiMasterWsrep(false)
		cluster.SetMultiMasterGroupRep(false)
	case "master-slave-no-gtid":
		cluster.SetMultiMasterRing(false)
		cluster.SetMultiTierSlave(false)
		cluster.SetForceSlaveNoGtid(true)
		cluster.SetMultiMaster(false)
		cluster.SetBinlogServer(false)
		cluster.SetMultiMasterWsrep(false)
		cluster.SetMultiMasterGroupRep(false)
		cluster.SetActivePassive(false)
	case "multi-master":
		cluster.SetMultiMasterRing(false)
		cluster.SetMultiTierSlave(false)
		cluster.SetForceSlaveNoGtid(false)
		cluster.SetMultiMaster(true)
		cluster.SetBinlogServer(false)
		cluster.SetMultiMasterWsrep(false)
		cluster.SetMultiMasterGroupRep(false)
		cluster.SetActivePassive(false)
	case "multi-tier-slave":
		cluster.SetMultiMasterRing(false)
		cluster.SetMultiTierSlave(true)
		cluster.SetForceSlaveNoGtid(false)
		cluster.SetMultiMaster(false)
		cluster.SetBinlogServer(false)
		cluster.SetMultiMasterWsrep(false)
		cluster.SetMultiMasterGroupRep(false)
		cluster.SetActivePassive(false)
	case "maxscale-binlog":
		cluster.SetMultiMasterRing(false)
		cluster.SetMultiTierSlave(false)
		cluster.SetForceSlaveNoGtid(false)
		cluster.SetMultiMaster(false)
		cluster.SetBinlogServer(true)
		cluster.SetMultiMasterWsrep(false)
		cluster.SetMultiMasterGroupRep(false)
		cluster.SetActivePassive(false)
	case "multi-master-ring":
		cluster.SetMultiTierSlave(false)
		cluster.SetForceSlaveNoGtid(false)
		cluster.SetMultiMaster(false)
		cluster.SetBinlogServer(false)
		cluster.SetMultiMasterRing(true)
		cluster.SetMultiMasterWsrep(false)
		cluster.SetMultiMasterGroupRep(false)
		cluster.SetActivePassive(false)
	case "multi-master-wsrep":
		cluster.SetMultiMasterRing(false)
		cluster.SetMultiTierSlave(false)
		cluster.SetForceSlaveNoGtid(false)
		cluster.SetMultiMaster(false)
		cluster.SetBinlogServer(false)
		cluster.SetMultiMasterRing(false)
		cluster.SetMultiMasterWsrep(true)
		cluster.SetMultiMasterGroupRep(false)
		cluster.SetActivePassive(false)
	case "multi-master-grprep":
		cluster.SetMultiMasterRing(false)
		cluster.SetMultiTierSlave(false)
		cluster.SetForceSlaveNoGtid(false)
		cluster.SetMultiMaster(false)
		cluster.SetBinlogServer(false)
		cluster.SetMultiMasterRing(false)
		cluster.SetMultiMasterWsrep(false)
		cluster.SetMultiMasterGroupRep(true)
		cluster.SetActivePassive(false)
	default:
		return errors.New("Invalid topology type, supported types are: master-slave, master-slave-no-gtid, multi-master, multi-tier-slave, maxscale-binlog, multi-master-ring, multi-master-wsrep, multi-master-grprep, active-passive, columnstore, master-slave-pg-stream, master-slave-pg-logical")
	}
	cluster.SetTopologyTarget(topology)
	return nil
}

func (cluster *Cluster) GetReplicationMasterServerID() uint64 {
	if len(cluster.slaves) == 0 {
		return 0
	}

	for _, sl := range cluster.slaves {
		sid := sl.GetReplicationServerID()
		if sid != 0 {
			return sid
		}
	}

	return 0
}

// FindMasterByReplicationServerID Find master by server id
// If found set the server with the same server id as master and return true
func (cluster *Cluster) FindMasterByReplicationServerID(sid uint64) bool {
	found := false

	// If multi-master is enabled, do not autodetect master
	if cluster.Conf.MultiMaster {
		return false
	}

	// loop through all servers
	for _, s := range cluster.Servers {
		if s.IsIgnored() {
			continue
		}
		// If sid found, and server is standalone and master not found, set it as master
		if s.State == stateUnconn && s.ServerID == sid {
			cluster.master = s
			cluster.master.SetMaster()
			cluster.master.SetReadWrite()
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "Server %s was autodetected as a master", s.URL)
			return true
		}
	}

	return found
}

// FindMasterByReplicationServerID Find master by server id
// If found set the server with the same server id as master and return true
func (cluster *Cluster) SetReadWriteAsMaster() bool {
	found := false

	// loop through all servers
	for _, s := range cluster.Servers {
		if s.IsIgnored() {
			continue
		}
		// If sid found, and server is standalone and master not found, set it as master
		if !s.IsDown() && s.IsReadWrite() {
			cluster.master = s
			if cluster.Conf.MultiMaster {
				cluster.master.SetMaster()
			} else {
				cluster.vmaster = s
			}

			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "Server %s was autodetected as a master", s.URL)
			return true
		}
	}

	return found
}

// standbyDesignateMaster is the standby's side of the last-non-slave fallback (GH-1847).
// In calm a standby keeps its last-known master whatever its view says tick after tick (a
// demoted master or a replica mid-repair both look like a "last non slave" for a few ticks)
// and takes the local candidate only when it knows none. It DOES re-designate when the
// master moved on it: in split brain, or once its last-known master has become a replica
// (LostArbitration attached the fenced old master to the winner's master, the standby's
// role is then to follow the winner and repoint its proxies off the fenced node). Never
// touches read_only: the winner already opened its master.
func (cluster *Cluster) standbyDesignateMaster(local *ServerMonitor) {
	if local == nil || cluster.master == local {
		return
	}
	if cluster.master != nil && !cluster.IsSplitBrain && !cluster.master.IsSlave {
		return // calm and the last-known master still stands: a standby never re-designates
	}
	why := "no master known, taken from the local view (provisional)"
	if cluster.master != nil {
		why = "the last-known master " + cluster.master.URL + " moved (split brain or attached as a replica), following the winner"
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "Standby: master of %s is %s: %s, nothing written", cluster.Name, local.URL, why)
	cluster.master = local
	cluster.master.SetMaster()
}

// standbyRearmMaster puts the master a standby knows back to Master when it answers again after
// failed checks (Suspect: fewer than failover-falsepositive-ping-counter, a name lookup timeout, a
// refused connection) and the topology confirms it: every replica of the cluster still replicates from
// it (masterFromReplicas, the proof of the first arming), none leads to another server. The topology
// discovery decides, never the server check. From #732 (2024) to v3.1.42 every monitor, active or
// standby, re-armed it in the last-non-slave branch ("Set master when master reconnect after become
// suspect"); the active still does there at every pass. Since GH-1847 (eca6887c4, v3.1.43) a standby
// goes to standbyDesignateMaster in that branch, which returns when its candidate already is its
// master: its master stayed Suspect for good, with its failure count (#2544). The same master only,
// re-armed with SetMaster as the active does (a master change time is recorded, as on the active): a
// standby never designates another master here, never opens it to writes and repoints no proxy
// leader; nothing is written on a server, no replication link changes. Not on the minority (failed
// arbitrator), which holds its view; not while a check of the pass is still running (its replication
// is unread, the next pass decides).
func (cluster *Cluster) standbyRearmMaster() {
	m := cluster.master
	if m == nil || cluster.IsActive() || cluster.IsFailedArbitrator || m.State != stateSuspect ||
		!m.answeredLastCheck() || !cluster.armsMasterFromReplicas() || cluster.serverCheckInFlight() {
		return
	}
	if proven, _ := cluster.masterFromReplicas(); proven != m {
		return
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo,
		"Standby: master %s of %s answers again and every replica replicates from it: back to Master, nothing written", m.URL, cluster.Name)
	m.SetMaster()
}
