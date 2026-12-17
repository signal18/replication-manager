// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/alert"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/state"
)

func (cluster *Cluster) CheckFailed() {
	// The failover check runs on every node regardless of active/standby
	// status — the 3.0 model. The arbitrator's per-failover winner check
	// (ActiveArbitration in the false-positive chain below) ensures exactly
	// one node fails over; gating the whole check on IsActive() made a
	// standby-but-healthy node unable to fail over even when it was the
	// legitimate authority.
	// Don't trigger a failover if a switchover is happening
	if cluster.StateMachine.IsInFailover() {
		cluster.SetState("ERR00001", state.State{ErrType: "WARNING", ErrDesc: clusterError["ERR00001"], ErrFrom: "CHECK"})
		return
	}
	if cluster.master == nil {
		// Galera: no virtual master (its last one failed before a restart of replication-manager,
		// or none ever routed) while a majority is up: elect one, in any failover mode (#2350)
		if cluster.galeraElectVirtualMaster() != nil {
			return
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Master not discovered, skipping failover check")
		return
	}
	cluster.reportReplicasLastReceived()
	// A new map each tick, published once complete: the cluster JSON (GET /api/clusters)
	// marshals the last one, and a map written while it is marshaled kills the process
	// ("concurrent map iteration and map write").
	checks := make(map[string]bool, 14)
	checks["FoundCandidateMaster"] = cluster.isFoundCandidateMaster()
	checks["BetweenFailoverTimeValid"] = cluster.isBetweenFailoverTimeValid()
	checks["NotHavingMySQLErrantTransaction"] = cluster.IsNotHavingMySQLErrantTransaction()
	checks["SameWsrepUUID"] = cluster.IsSameWsrepUUID()
	checks["MaxMasterFailedCountReached"] = cluster.isMaxMasterFailedCountReached()
	// Ask the arbitrator only when the answer is decisive: the master has
	// failed and a failover is being evaluated. The /arbitrator endpoint
	// runs an election, so probing it in peace time (every tick here, plus
	// a periodic status probe) minted transient Elected rows on the
	// arbitrator — the peer probing seconds later read them and flapped
	// active/passive (ERR00022 on every cluster). Old arbitrators keep that
	// behavior forever, so an upgraded client must not probe them idly.
	// failoverArbitrationCheck also opens ERR00022 when it refuses (a standby leaving the
	// failover to its live active, or an arbitrator that did not name this node winner).
	checks["ActiveArbitration"] = cluster.failoverArbitrationCheck()
	checks["MaxClusterFailoverCountNotReached"] = cluster.isMaxClusterFailoverCountNotReached()
	checks["AutomaticFailover"] = cluster.isAutomaticFailover()
	checks["MasterFailed"] = cluster.isMasterFailed()
	checks["NotFirstSlave"] = cluster.isNotFirstSlave()
	checks["ArbitratorAlive"] = cluster.isArbitratorAlive()
	checks["NotExternalOk"] = !cluster.isExternalOk()
	checks["NotOneSlaveHeartbeatIncreasing"] = !cluster.isOneSlaveHeartbeatIncreasing()
	checks["NotMaxscaleSupectRunning"] = !cluster.isMaxscaleSupectRunning()

	cluster.FalsePositiveChecks.Store(checks)

	if checks["FoundCandidateMaster"] &&
		checks["BetweenFailoverTimeValid"] &&
		checks["NotHavingMySQLErrantTransaction"] &&
		checks["SameWsrepUUID"] &&
		checks["MaxMasterFailedCountReached"] &&
		checks["ActiveArbitration"] &&
		checks["MaxClusterFailoverCountNotReached"] &&
		checks["AutomaticFailover"] &&
		checks["MasterFailed"] &&
		checks["NotFirstSlave"] &&
		checks["ArbitratorAlive"] &&
		checks["NotExternalOk"] &&
		checks["NotOneSlaveHeartbeatIncreasing"] &&
		checks["NotMaxscaleSupectRunning"] {
		cluster.MasterFailover(true)
		cluster.failoverCond.Send <- true
	}
	if checks["MasterFailed"] && checks["AutomaticFailover"] {
		cluster.SetState("ERR00097", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00097"], checks), ErrFrom: "CHECK"})
	}
}

func (cluster *Cluster) isSlaveElectableForSwitchover(sl *ServerMonitor, forcingLog bool) bool {
	//Ignore if child cluster
	if sl.GetSourceClusterName() != cluster.Name {
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, config.LvlWarn, "Slave %s is in child cluster. Skipping", sl.URL)
		return false
	}

	ss, err := sl.GetSlaveStatus(sl.ReplicationSourceName)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Error in getting slave status in testing slave electable for switchover %s: %s  ", sl.URL, err)
		return false
	}
	hasBinLogs, err := cluster.IsEqualBinlogFilters(cluster.master, sl)
	if err != nil {
		// if cluster.Conf.LogLevel > 1 || forcingLog {
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, config.LvlWarn, "Could not check binlog filters on %s", sl.URL)
		// }
		return false
	}
	if (!cluster.Conf.SwitchLowerRelease) && (sl.DBVersion.Major < cluster.master.DBVersion.Major || (sl.DBVersion.Major == cluster.master.DBVersion.Major && sl.DBVersion.Minor < cluster.master.DBVersion.Minor)) {
		// if cluster.Conf.LogLevel > 1 || forcingLog {
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, config.LvlWarn, "Could not elect a minor version as leader without enabing switchover-lower-release %s", sl.URL)
		// }
		return false
	}
	if !hasBinLogs && cluster.Conf.CheckBinFilter {
		// if cluster.Conf.LogLevel > 1 || forcingLog {
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, config.LvlWarn, "Binlog filters differ on master and slave %s. Skipping", sl.URL)
		// }
		return false
	}
	if !cluster.IsEqualReplicationFilters(cluster.master, sl) && cluster.Conf.CheckReplFilter {
		// if cluster.Conf.LogLevel > 1 || forcingLog {
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, config.LvlWarn, "Replication filters differ on master and slave %s. Skipping", sl.URL)
		// }
		return false
	}
	if cluster.Conf.SwitchGtidCheck && !cluster.IsCurrentGTIDSync(sl, cluster.master) && cluster.Conf.RplChecks {
		// if cluster.Conf.LogLevel > 1 || forcingLog {
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, config.LvlWarn, "Equal-GTID option is enabled and GTID position on slave %s differs from master. Skipping", sl.URL)
		// }
		return false
	}
	if sl.HaveSemiSync && !sl.SemiSyncSlaveStatus && cluster.Conf.SwitchSync && cluster.Conf.RplChecks {
		// if cluster.Conf.LogLevel > 1 || forcingLog {
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, config.LvlWarn, "Semi-sync slave %s is out of sync. Skipping", sl.URL)
		// }
		return false
	}

	if !ss.SecondsBehindMaster.Valid && cluster.Conf.RplChecks {
		// if cluster.Conf.LogLevel > 1 || forcingLog {
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, config.LvlWarn, "Slave %s is stopped. Skipping", sl.URL)
		// }
		return false
	}

	if sl.IsMaxscale || sl.IsRelay {
		// if cluster.Conf.LogLevel > 1 || forcingLog {
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, config.LvlWarn, "Slave %s is a relay slave. Skipping", sl.URL)
		// }
		return false
	}

	if sl.HasErrantTransactions() {
		cluster.LogModulePrintf(forcingLog, config.ConstLogModWriterElection, config.LvlWarn, "Slave %s has errent transactions. Skipping", sl.URL)
		return false
	}

	return true
}

func (cluster *Cluster) isAutomaticFailover() bool {
	// ColumnStore: each server is its own failover service, OpenSVC restarts the master
	// on another node with its volume; a promotion at the same time would race it (#2021)
	if cluster.HasConfigTopoColumnstore() {
		if cluster.master == nil || !cluster.master.IsFailed() {
			return false
		}
		cluster.SetState("WARN0244", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0244"], cluster.Name), ErrFrom: "CHECK"})
		return false
	}
	// Galera: the cluster fails over by itself while a majority is up; replication-manager only
	// moves its virtual master, a switchover, in any failover mode and with no operator, as soon
	// as the Primary component has a synced node (#2350). With none, nothing moves.
	if cluster.isGaleraTopology() {
		return cluster.galeraHasMajority()
	}
	if !cluster.Conf.Interactive {
		return true
	}
	// An operator failover is awaited only once the master has failed, and never on group
	// replication: the group elects its PRIMARY and replication-manager follows it (#2180)
	if cluster.isMasterFailed() && cluster.GetTopology() != config.TopoMultiMasterGrouprep {
		cluster.SetState("ERR00002", state.State{ErrType: "ERR00002", ErrDesc: clusterError["ERR00002"], ErrFrom: "CHECK"})
	}
	return false
}

func (cluster *Cluster) isMasterFailed() bool {
	//if master not discover, we can considered it not failed
	//can cause infinity loops if set to true
	/*if cluster.master == nil {
		return false
	}*/
	master := cluster.GetMaster()
	if master == nil {
		return false
	}
	if master.State == stateFailed {
		return true
	}
	return false
}

// isMaxMasterFailedCountReach test tentative to connect
func (cluster *Cluster) isMaxMasterFailedCountReached() bool {
	// no illimited failed count

	if m := cluster.GetMaster(); m != nil && m.FailCount >= cluster.Conf.MaxFail {
		cluster.SetState("WARN0023", state.State{ErrType: "WARNING", ErrDesc: clusterError["WARN0023"], ErrFrom: "CHECK"})
		return true
	}
	return false
}

func (cluster *Cluster) isMaxClusterFailoverCountNotReached() bool {
	// illimited failed count
	//cluster.LogModulePrintf(cluster.Conf.Verbose,config.ConstLogModGeneral,"CHECK: Failover Counter Reach")
	// Galera: moving the virtual master is a switchover, not a promotion: never limited (#2350)
	if cluster.Conf.FailLimit == 0 || cluster.isGaleraTopology() {
		return true
	}
	if cluster.FailoverCtr == cluster.Conf.FailLimit {
		cluster.SetState("ERR00027", state.State{ErrType: config.LvlErr, ErrDesc: clusterError["ERR00027"], ErrFrom: "CHECK"})
		return false
	}
	return true
}

func (cluster *Cluster) isBetweenFailoverTimeValid() bool {
	// illimited failed count
	rem := (cluster.FailoverTs + cluster.Conf.FailTime) - time.Now().Unix()
	if cluster.Conf.FailTime == 0 || cluster.isGaleraTopology() { // Galera: a switchover (#2350)
		return true
	}
	//	cluster.LogModulePrintf(cluster.Conf.Verbose,config.ConstLogModGeneral,"CHECK: Failover Time to short with previous failover")
	if rem > 0 {
		cluster.SetState("ERR00029", state.State{ErrType: config.LvlErr, ErrDesc: clusterError["ERR00029"], ErrFrom: "CHECK"})
		return false
	}
	return true
}

func (cluster *Cluster) isOneSlaveHeartbeatIncreasing() bool {
	// Split-brain simulator: a simulated master death is a REAL death for the
	// test. We only cut repman's view of the master, so db->db replication is
	// still live and the slave keeps getting heartbeats — which would (wrongly)
	// raise ERR00028 ("slave can still communicate with the master") and veto
	// failover forever. Disable this false-positive guard while that mode holds
	// (tracked as VSPLIT0005 so the disable is visible in the state timeline).
	if cluster.IsSplitBrainSimulatorEnabledSlaveCanReachMaster() {
		return false
	}
	if !cluster.Conf.CheckFalsePositiveHeartbeat || !cluster.isMasterFailed() {
		return false
	}

	// A direct replica that received a heartbeat (idle master) or an event (busy master)
	// within the window proves the master alive. Read from what the tick recorded
	// (srv_heartbeat.go), with no wait: the global SLAVE_RECEIVED_HEARTBEATS this read before
	// counted only MariaDB's default connection and does not exist on MySQL 5.7+ (#2208).
	found := false
	for _, slave := range cluster.slaves {
		if !cluster.isDirectReplicaOfMaster(slave) {
			continue
		}
		age, received := slave.GetReplicationLastReceivedAge()
		window := slave.falsePositiveHeartbeatWindow()
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg,
			"Slave %s last received from the master %s ago (received %t), window %s", slave.URL, age, received, window)
		if received && age < window {
			cluster.SetState("ERR00028", state.State{
				ErrType: config.LvlErr,
				ErrDesc: fmt.Sprintf(clusterError["ERR00028"], slave.URL, age.Round(100*time.Millisecond), window),
				ErrFrom: "CHECK",
			})
			found = true
		}
	}
	return found
}

func (cluster *Cluster) isMaxscaleSupectRunning() bool {
	if !cluster.Conf.MxsOn {
		return false
	}
	if !cluster.Conf.CheckFalsePositiveMaxscale {
		return false
	}
	//cluster.LogModulePrintf(cluster.Conf.Verbose,config.ConstLogModGeneral,"CHECK: Failover Maxscale Master Satus")
	var mxsProxy *MaxscaleProxy
	for _, p := range cluster.Proxies {
		if mp, ok := p.(*MaxscaleProxy); ok {
			mxsProxy = mp
			break
		}
	}
	if mxsProxy == nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "No MaxScale proxy configured for false-positive check")
		return false
	}
	// Reuses newMaxscaleClient() rather than building a parallel MaxScale{}
	// literal here: that's the one place that resolves the K8s Service DNS
	// host and honors maxscale-rest-api, so a hand-rolled client here would
	// silently fall back to a raw MxsHost (unresolvable on Kubernetes) and
	// the legacy MaxAdmin protocol even when REST is configured.
	m := mxsProxy.newMaxscaleClient()
	err := m.Connect()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Could not connect to MaxScale: %v", err)
		return false
	}
	defer m.Close()
	if cluster.master.MxsServerName == "" {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "MaxScale server name undiscovered")
		return false
	}
	//disable monitoring

	var monitor string
	if mxsProxy.MaxscaleUsesMaxinfo() {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Getting Maxscale monitor via maxinfo")
		m.GetMaxInfoMonitors("http://" + mxsProxy.GetHost() + ":" + strconv.Itoa(cluster.Conf.MxsMaxinfoPort) + "/monitors")
		monitor = m.GetMaxInfoStoppedMonitor()

	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Getting Maxscale monitor via maxadmin")
		_, err = m.ListMonitors()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "MaxScale client could not list monitors: %s", err)
			return false
		}
		monitor = m.GetStoppedMonitor()
	}
	if monitor != "" {
		cmd := "Restart monitor \"" + monitor + "\""
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO : %s", cmd)
		err = m.RestartMonitor(monitor)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "MaxScale client could not startup monitor: %s", err)
			return false
		}
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "MaxScale Monitor not found")
		return false
	}

	time.Sleep(time.Duration(cluster.Conf.CheckFalsePositiveMaxscaleTimeout) * time.Second)
	if strings.Contains(cluster.master.MxsServerStatus, "Running") {
		cluster.SetState("ERR00030", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00030"], cluster.master.MxsServerStatus), ErrFrom: "CHECK"})
		return true
	}
	return false
}

func (cluster *Cluster) isFoundCandidateMaster() bool {

	if cluster.IsTopologyActivePassive() {
		return true
	}
	var key int
	if cluster.Conf.MultiMasterGrouprep {
		key = cluster.electSwitchoverGroupReplicationCandidate(cluster.slaves, true)
	} else {
		key = cluster.electFailoverCandidate(cluster.slaves, false)
	}
	if key == -1 {
		// No candidates found in slaves list
		cluster.SetState("ERR00032", state.State{ErrType: config.LvlErr, ErrDesc: clusterError["ERR00032"], ErrFrom: "CHECK"})
		return false
	}
	return true
}

// standbyLeavesFailoverToActive reports whether this monitor is a standby of an arbitrated pair
// whose active peer is alive: arbitration on, this cluster standby, and no split brain (the
// server-level peer heartbeat still answers; Heartbeat pushes it down as IsSplitBrain). Such a
// standby does not fail over (#2040).
func (cluster *Cluster) standbyLeavesFailoverToActive() bool {
	return cluster.Conf.Arbitration && !cluster.IsActive() && !cluster.IsSplitBrain
}

// failoverArbitrationCheck is the ActiveArbitration condition of CheckFailed. True while the
// master has not failed (nothing to decide, the arbitrator is not asked). Once it has failed: a
// standby whose active peer is alive leaves the failover to it and does not ask the arbitrator
// (the active never reports to the arbitrator in calm, so a standby asking first won the lease
// and failed over under a healthy active, #2040; ERR00022 says why it waits); otherwise the
// arbitrator's verdict decides.
func (cluster *Cluster) failoverArbitrationCheck() bool {
	if !cluster.isMasterFailed() {
		return true
	}
	if cluster.standbyLeavesFailoverToActive() {
		cluster.SetState("ERR00022", state.State{ErrType: config.LvlErr, ErrDesc: clusterError["ERR00022"], ErrFrom: "CHECK"})
		return false
	}
	return cluster.isActiveArbitration()
}

func (cluster *Cluster) isActiveArbitration() bool {

	if !cluster.Conf.Arbitration {
		return true
	}
	// (the end of the licence never turns arbitration off, T34, #2529: no licence check here)

	// Split-brain simulator: arbitrator link cut — cannot confirm we are the winner, so the
	// failover gate must fail (fail-safe: no promotion when isolated).
	if cluster.IsArbitratorFailureSimulated() {
		cluster.SetState("ERR00022", state.State{ErrType: config.LvlErr, ErrDesc: clusterError["ERR00022"], ErrFrom: "CHECK"})
		return false
	}
	url := cluster.arbitratorURL("/arbitrator")
	var mst string
	if cluster.master != nil {
		mst = cluster.master.URL
	}
	hosts := len(cluster.GetServers())
	failed := cluster.CountFailed(cluster.GetServers())
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModArbitration, config.LvlDbg, "isActiveArbitration: sending hosts=%d failed=%d cluster=%s", hosts, failed, cluster.Name)
	var jsonStr = []byte(`{"uuid":"` + cluster.runUUID + `","secret":"` + cluster.Conf.ArbitrationSasSecret + `","cluster":"` + cluster.Name + `","master":"` + mst + `","id":` + strconv.Itoa(cluster.Conf.ArbitrationSasUniqueId) + `,"hosts":` + strconv.Itoa(hosts) + `,"failed":` + strconv.Itoa(failed) + `}`)
	req, _ := http.NewRequest("POST", url, bytes.NewBuffer(jsonStr))
	req.Header.Set("X-Custom-Header", "myvalue")
	req.Header.Set("Content-Type", "application/json")

	// Bounded timeout: a cut arbitrator link (real split brain, or the
	// split-brain simulator's blackhole) must make this probe FAIL, not hang —
	// an unbounded client would freeze the monitor tick (and shutdown) forever.
	client := &http.Client{Timeout: time.Duration(cluster.Conf.ArbitrationReadTimout) * time.Millisecond}
	resp, err := client.Do(req)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "%s", err.Error())
		cluster.SetState("ERR00022", state.State{ErrType: config.LvlErr, ErrDesc: clusterError["ERR00022"], ErrFrom: "CHECK"})
		return false
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)

	type response struct {
		Arbitration string `json:"arbitration"`
	}
	var r response
	err = json.Unmarshal(body, &r)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Arbitrator sent invalid JSON")
		cluster.SetState("ERR00022", state.State{ErrType: config.LvlErr, ErrDesc: clusterError["ERR00022"], ErrFrom: "CHECK"})
		return false
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModArbitration, config.LvlDbg, "isActiveArbitration: reply arbitration=%s (my status=%s)", r.Arbitration, cluster.Status)
	if r.Arbitration == "winner" {
		if cluster.StateMachine.IsInState("ERR00022") {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Arbitrator says: winner")
		}
		return true
	}
	cluster.SetState("ERR00022", state.State{ErrType: config.LvlErr, ErrDesc: clusterError["ERR00022"], ErrFrom: "CHECK"})
	return false
}

func (cluster *Cluster) isExternalOk() bool {
	// Split-brain simulator: during a simulated master/db death, an external
	// probe that still reaches the live DB must not mask the failure (same
	// slave-can-reach-master mode as the ERR00028 guard, tracked as VSPLIT0005).
	if cluster.IsSplitBrainSimulatorEnabledSlaveCanReachMaster() {
		return false
	}
	if !cluster.Conf.CheckFalsePositiveExternal {
		return false
	}
	//cluster.LogModulePrintf(cluster.Conf.Verbose,config.ConstLogModGeneral,"CHECK: Failover External Request")
	if cluster.master == nil {
		return false
	}
	url := "http://" + cluster.master.Host + ":" + strconv.Itoa(cluster.Conf.CheckFalsePositiveExternalPort)
	// bounded by the connect timeout: the failover check runs it at every tick
	resp, err := (&http.Client{Timeout: cluster.dbConnectTimeout()}).Get(url)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode == 200 {
		cluster.SetState("ERR00031", state.State{ErrType: config.LvlErr, ErrDesc: clusterError["ERR00031"], ErrFrom: "CHECK"})
		return true
	}
	return false
}

func (cluster *Cluster) isArbitratorAlive() bool {
	if !cluster.Conf.Arbitration {
		return true
	}
	if cluster.IsFailedArbitrator {
		cluster.SetState("ERR00055", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00055"], cluster.Conf.ArbitrationSasHosts), ErrFrom: "CHECK"})
		return false
	}
	return true
}

func (cluster *Cluster) isNotFirstSlave() bool {
	// let the failover doable if interactive or failover on first slave
	if cluster.Conf.Interactive || cluster.Conf.FailRestartUnsafe {
		return true
	}
	// do not failover if master info is unknowned:
	// - first replication-manager start on no topology
	// - all cluster down
	if cluster.GetMaster() == nil {
		cluster.SetState("ERR00026", state.State{ErrType: config.LvlErr, ErrDesc: clusterError["ERR00026"], ErrFrom: "CHECK"})
		return false
	}

	return true
}

// Check that mandatory flags have correct values. This is not part of the state machine and mandatory flags
// must lead to Fatal errors if initialized with wrong values.

func (cluster *Cluster) isValidConfig() error {

	// if slaves option has been supplied, split into a slice.
	if cluster.Conf.Hosts == "" {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "No hosts list specified")
		return errors.New("No hosts list specified")
	}

	// validate users
	if cluster.Conf.User == "" {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "No master user/pair specified")
		return errors.New("No master user/pair specified")
	}

	if cluster.Conf.RplUser == "" {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "No replication user/pair specified")
		return errors.New("No replication user/pair specified")
	}

	// Check if ignored servers are included in Host List
	if cluster.Conf.IgnoreSrv != "" {
		ihosts := strings.Split(cluster.Conf.IgnoreSrv, ",")
		for _, host := range ihosts {
			if !strings.Contains(cluster.Conf.Hosts, host) {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, clusterError["ERR00059"], host)
			}
		}
	}

	// Check if preferred master is included in Host List
	pfa := strings.Split(cluster.Conf.PrefMaster, ",")

	for _, host := range pfa {
		if !strings.Contains(cluster.Conf.Hosts, host) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, clusterError["ERR00074"], host)
		}
	}

	return nil
}

func (cluster *Cluster) IsEqualBinlogFilters(m *ServerMonitor, s *ServerMonitor) (bool, error) {

	return m.MasterStatus.Binlog_Do_DB == s.MasterStatus.Binlog_Do_DB && m.MasterStatus.Binlog_Ignore_DB == s.MasterStatus.Binlog_Ignore_DB, nil
}

func (cluster *Cluster) IsEqualReplicationFilters(m *ServerMonitor, s *ServerMonitor) bool {

	return m.Variables.Get("REPLICATE_DO_TABLE") == s.Variables.Get("REPLICATE_DO_TABLE") &&
		m.Variables.Get("REPLICATE_IGNORE_TABLE") == s.Variables.Get("REPLICATE_IGNORE_TABLE") &&
		m.Variables.Get("REPLICATE_WILD_DO_TABLE") == s.Variables.Get("REPLICATE_WILD_DO_TABLE") &&
		m.Variables.Get("REPLICATE_WILD_IGNORE_TABLE") == s.Variables.Get("REPLICATE_WILD_IGNORE_TABLE") &&
		m.Variables.Get("REPLICATE_DO_DB") == s.Variables.Get("REPLICATE_DO_DB") &&
		m.Variables.Get("REPLICATE_IGNORE_DB") == s.Variables.Get("REPLICATE_IGNORE_DB")
}

func (cluster *Cluster) IsCurrentGTIDSync(m *ServerMonitor, s *ServerMonitor) bool {

	sGtid := s.Variables.Get("GTID_CURRENT_POS")
	mGtid := m.Variables.Get("GTID_CURRENT_POS")
	return sGtid == mGtid
}

func (cluster *Cluster) CheckCapture(st state.State) {
	if !cluster.Conf.MonitorCapture {
		return
	}

	if strings.Contains(cluster.Conf.MonitorCaptureTrigger, st.ErrKey) {

		var cstate *state.CapturedState

		// Check captured state
		SM := cluster.GetStateMachine()
		if cs, ok := SM.GetCapturedState(st.ErrKey); ok {
			cstate = cs
		} else {
			cstate = new(state.CapturedState)
			cstate.Parse(st)
			SM.AddToCapturedState(st.ErrKey, cstate)
		}

		//Capture if the server is not logged
		if st.ServerUrl != "" && !cstate.Contains(st.ServerUrl) {
			srv := cluster.GetServerFromURL(st.ServerUrl)
			if srv != nil {
				//Add entry to captured state
				srv.Capture(cstate)
			}
		}
	}
}

// CheckAlert sends a state of monitoring-alert-trigger that opened or cleared in the HA
// state machine to the alert channels (T5).
func (cluster *Cluster) CheckAlert(st state.State, resolved bool) {
	if cluster.Conf.MonitoringAlertTrigger == "" {
		return
	}

	if strings.Contains(cluster.Conf.MonitoringAlertTrigger, st.ErrKey) {
		kind := AlertStateOpened
		if resolved {
			kind = AlertStateResolved
		}
		ev := AlertEvent{
			Kind:     kind,
			State:    st,
			Domain:   ConstAlertDomainHA,
			Resolved: resolved,
			Alert: alert.Alert{
				Instance: cluster.GetInstanceAddress(),
				Cluster:  cluster.Name,
				State:    st.ErrDesc,
				Resolved: resolved,
			},
		}
		if err := cluster.sendAlertEvent(ev); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Could not send alert: %s ", err)
		}
	}
}

// SendAlert sends a server state change to the alert channels.
func (cluster *Cluster) SendAlert(a alert.Alert) error {
	return cluster.sendAlertEvent(AlertEvent{Kind: AlertServerStateChange, Alert: a})
}

// sendAlertEvent hands a state alert to the channels (mail, script, Alertmanager, Telegram),
// on the active monitor, outside an intervention and the alert-disable window.
func (cluster *Cluster) sendAlertEvent(ev AlertEvent) error {
	if cluster.Status != ConstMonitorActif && cluster.IsDiscovered() {
		return nil
	}

	if cluster.IsAlertDisable {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Cancel alert caused by alert disabled from scheduler")
		return nil
	}

	if cluster.IsIntervention || cluster.IsAlertDisable {
		cluster.IncrementSuppressedAlerts()
		return nil
	}

	cluster.dispatchAlert(ev)
	return nil
}

func (cluster *Cluster) CheckSendMail() {
	if cluster.failSendCount.Load() > 3 {
		cluster.SetState("WARN0138", state.State{ErrType: "WARN", ErrDesc: clusterError["WARN0138"], ErrFrom: "CHECK"})
	}
}

// ErrChecksumNoMaster is returned when a table checksum is asked while the
// cluster has no known master.
var ErrChecksumNoMaster = errors.New("master not discovered")

// ErrChecksumTableUnknown is returned when a table checksum is asked for a table
// missing from the master's table dictionary (dropped, or created after the
// last schema refresh).
var ErrChecksumTableUnknown = errors.New("table not in the master's table dictionary: retry after the next schema refresh")

// ChecksumTableEntry returns the master and its dictionary entry for
// schema.table, the two things a table checksum needs. It never panics: a nil
// master gives ErrChecksumNoMaster, a table missing from the dictionary gives
// ErrChecksumTableUnknown (#2465). The API calls it before starting a checksum
// so that the caller gets a clear answer.
func (cluster *Cluster) ChecksumTableEntry(schema string, table string) (*ServerMonitor, *dbhelper.Table, error) {
	master := cluster.GetMaster()
	if master == nil {
		return nil, nil, ErrChecksumNoMaster
	}
	if master.DictTables == nil {
		return master, nil, ErrChecksumTableUnknown
	}
	t := master.DictTables.Get(schema + "." + table)
	if t == nil {
		return master, nil, ErrChecksumTableUnknown
	}
	return master, t, nil
}

// checksumResultTableDDL creates the table of the chunks' checksums. It carries its primary key
// from the start: a server with innodb_force_primary_key refuses a table without one (1173), and
// the checksum ended NA before its first chunk.
func checksumResultTableDDL(columnDefPredicate string) string {
	return "/* replication-manager */ CREATE OR REPLACE TABLE replication_manager_schema.table_checksum(chunkId BIGINT NOT NULL,chunkRangeCondition varchar(8000) , " +
		columnDefPredicate + ",chunkCheckSum BIGINT UNSIGNED, PRIMARY KEY (chunkId) ) ENGINE=INNODB"
}

// checksumChunkTableDDL creates the table of the chunks of schema.table (chunkSize rows each,
// their primary key bounds). The primary key is declared in the CREATE ... SELECT itself, not
// added after: innodb_force_primary_key refuses the table before an ALTER could add it (1173).
func checksumChunkTableDDL(schema string, table string, shardListPredicate string, chunkSize int) string {
	return "CREATE OR REPLACE TABLE replication_manager_schema.table_chunk (chunkId BIGINT NOT NULL, PRIMARY KEY (chunkId)) ENGINE=INNODB " +
		"SELECT FLOOR((@rows:=@rows+1/" + fmt.Sprintf("%d", chunkSize) + ")) as chunkId, " +
		shardListPredicate + " FROM " + schema + "." + table + " FORCE INDEX(PRIMARY), (SELECT @rows:=0 FROM DUAL) A group by chunkId"
}

// checksumOneTable is the checksum of one table run by the loops over the tables, replaced in tests.
var checksumOneTable = (*Cluster).CheckTableChecksum

func (cluster *Cluster) CheckAllTableChecksum() bool {
	return cluster.checksumTables("")
}

func (cluster *Cluster) CheckAllTableChecksumSchema(name string) bool {
	return cluster.checksumTables(name)
}

// checksumTables checksums every table of schema on the master, every table when schema is "":
// true when one differs on a replica (ER). Only the tables it will process are marked waiting
// (WA): a schema checksum marked every table of every schema and checksummed only its own, the
// other tables stayed WA, ChecksumIsRunning stayed true and no later run reset the results. A
// cancel stops the loop before the next table, and the tables it did not reach are set NA, not
// left WA (#2465).
func (cluster *Cluster) checksumTables(schema string) bool {
	master := cluster.GetMaster()
	if master == nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Checksum of the tables of %q, master not discovered", schema)
		return false
	}
	cluster.ChecksumCleanResult(schema)
	cluster.checksumRunning.Add(1)
	defer cluster.checksumRunning.Add(-1)
	hasErrors := false
	cancelGen := cluster.checksumCancel.Load()
	for _, t := range master.GetTables() {
		if schema != "" && t.TableSchema != schema {
			continue
		}
		if cluster.checksumCancel.Load() != cancelGen {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Checksum of the tables cancelled before %s.%s", t.TableSchema, t.TableName)
			break
		}
		if checksumOneTable(cluster, t.TableSchema, t.TableName) == "ER" {
			hasErrors = true
		}
	}
	cluster.checksumSetNotReached(master, schema)
	cluster.ChecksumSetResultOnSlave()
	return hasErrors
}

// checksumSetNotReached sets NA on the tables of schema ("" every one) still waiting (WA) once
// a loop over the tables ended: a cancel stopped it before them.
func (cluster *Cluster) checksumSetNotReached(master *ServerMonitor, schema string) {
	if master.DictTables == nil {
		return
	}
	for _, t := range master.GetTables() {
		if schema != "" && t.TableSchema != schema {
			continue
		}
		if tm := master.DictTables.Get(t.TableSchema + "." + t.TableName); tm != nil && tm.TableSync == "WA" {
			tm.TableSync = "NA"
			master.DictTables.Set(t.TableSchema+"."+t.TableName, tm)
		}
	}
}

// CheckTableChecksum checksums schema.table on the master and compares the
// chunks on every replica. It returns the table sync status (OK, ER, PR, NA).
// A nil master or a table missing from the master's dictionary returns "NA"
// with a log line and leaves the monitor running (#2465). The master is read
// once: a failover during the checksum does not turn it nil under our feet.
func (cluster *Cluster) CheckTableChecksum(schema string, table string) string {
	cancelGen := cluster.checksumCancel.Load()
	master, t, err := cluster.ChecksumTableEntry(schema, table)
	if err == ErrChecksumNoMaster {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Checksum master table %s.%s, master not discovered", schema, table)
		return "NA"
	}
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Checksum master table %s.%s skipped: %s", schema, table, err)
		return "NA"
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Checksum master table %s.%s %s", schema, table, master.URL)
	if t.TableSync == "PR" {
		return "PR"
	}
	cluster.checksumRunning.Add(1)
	defer cluster.checksumRunning.Add(-1)
	t.TableSync = "PR"
	master.DictTables.Set(schema+"."+table, t)

	if cluster.IsInSchemaTableList(cluster.Conf.MonitorChecksumIgnoreTables, schema, table) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Ignore master table %s.%s found in Monitor-checksum-ignore-tables", schema, table)
		t.TableSync = "NA"
		master.DictTables.Set(schema+"."+table, t)
		return "NA"
	}
	Conn, err := master.GetNewDBConn()
	if err != nil {
		return cluster.checksumFailed(master, t, schema, table, fmt.Sprintf("Error connection in exec query no log %s", err))
	}
	defer Conn.Close()

	Conn.SetConnMaxLifetime(3595 * time.Second)
	pk, _ := master.GetTablePK(schema, table)
	if pk == "" {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Checksum, no primary key for table %s.%s", schema, table)
		t.TableSync = "NA"
		master.DictTables.Set(schema+"."+table, t)
		return "NA"
	}

	pks := strings.Split(pk, ",")
	if len(pks) > 1 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Checksum, composit primary key for table %s.%s", schema, table)
	}

	Conn.Exec("CREATE DATABASE IF NOT EXISTS replication_manager_schema")
	Conn.Exec("USE replication_manager_schema")
	Conn.Exec("SET SESSION TRANSACTION ISOLATION LEVEL REPEATABLE READ")
	Conn.Exec("SET SESSION group_concat_max_len = 1000000")

	Conn.Exec("SET SESSION binlog_format = 'ROW'")
	var md5Sum string
	err = Conn.QueryRowx("SELECT CONCAT( \"SUM(CRC32(CONCAT(\" , GROUP_CONCAT( CONCAT( \"IFNULL(\" , COLUMN_NAME, \",'N')\")),\")))\") as fields FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA ='" + schema + "' AND TABLE_NAME='" + table + "'").Scan(&md5Sum)
	if err != nil {
		return cluster.checksumFailed(master, t, schema, table, fmt.Sprintf("ERROR: Could not get SQL md5Sum: %v", err))
	}

	// build predicate iterating over each pk columns
	wherePredicate := ""
	columnDefPredicate := ""
	columnListPredicate := ""
	bColumnListPredicate := ""
	shardListPredicate := ""
	rangeCondition := ""
	if len(pks) == 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Table %s.%s has no primary key, cannot create chunk table", schema, table)
		t.TableSync = "NA"
		master.DictTables.Set(schema+"."+table, t)
		return "NA"
	}
	// Re-read the entry: a schema refresh may have replaced it since the start
	// (or removed it, then keep ours).
	tm := master.DictTables.Get(schema + "." + table)
	if tm == nil {
		tm = t
	}

	//	var ftype string
	for _, p := range pks {
		if columnDefPredicate != "" {
			columnDefPredicate += " , "
			wherePredicate += " AND "
			columnListPredicate += " , "
			bColumnListPredicate += " , "
			shardListPredicate += " , "
			rangeCondition += " ,' AND ', "
		}
		columnType := master.GetTableColumDef(schema, table, p)
		columnDefPredicate = columnDefPredicate + " Min_" + p + " " + columnType + ", Max_" + p + " " + columnType
		wherePredicate = wherePredicate + " A." + p + " >= B.Min_" + p + " AND A." + p + "<= B.Max_" + p + " "
		columnListPredicate = columnListPredicate + p + " "
		bColumnListPredicate = bColumnListPredicate + " B.Min_" + p + " , B.Max_" + p
		rangeCondition = rangeCondition + "'A." + p + " >=" + dbhelper.SendQuote(columnType) + "',B.Min_" + p + ",'" + dbhelper.SendQuote(columnType) + " AND A." + p + "<=" + dbhelper.SendQuote(columnType) + "', B.Max_" + p + ",'" + dbhelper.SendQuote(columnType) + "'"
		shardListPredicate = shardListPredicate + " MIN(" + p + ") AS  Min_" + p + " , MAX(" + p + ") AS Max_" + p + " "
	}

	_, err = Conn.Exec(checksumResultTableDDL(columnDefPredicate))
	if err != nil {
		return cluster.checksumFailed(master, t, schema, table, fmt.Sprintf("Error creating checksum table: %s", err))
	}
	chunkSize := 2000
	query := checksumChunkTableDDL(schema, table, shardListPredicate, chunkSize)

	_, err = Conn.Exec(query)
	if err != nil {
		return cluster.checksumFailed(master, t, schema, table, fmt.Sprintf("Error creating chunk table: %s", err))
	}
	rows, err := Conn.Queryx("SELECT chunkId FROM replication_manager_schema.table_chunk")
	if err != nil {
		return cluster.checksumFailed(master, t, schema, table, fmt.Sprintf("ERROR: Could not load chunks %s", err))
	}
	var chunks []dbhelper.Chunk
	for rows.Next() {
		var c dbhelper.Chunk
		if err := rows.Scan(&c.ChunkId); err != nil {
			rows.Close()
			return cluster.checksumFailed(master, t, schema, table, fmt.Sprintf("ERROR: Could not scan chunk %s", err))
		}
		chunks = append(chunks, c)
	}
	rows.Close()
	if len(chunks) == 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Finished checksum table %s.%s (no chunks)", schema, table)
		t.TableSync = "NA"
		master.DictTables.Set(schema+"."+table, t)
		return "NA"
	}
	_, err = Conn.Exec("SET SESSION binlog_format = STATEMENT")
	if err != nil {
		return cluster.checksumFailed(master, t, schema, table, fmt.Sprintf("ERROR: Could not switch to statement based %s", err))
	}
	query = "INSERT INTO replication_manager_schema.table_checksum SELECT chunkId, CONCAT(" + rangeCondition + ") as chunkRangeCondition," + bColumnListPredicate + " ," + md5Sum + " as chunkCheckSum FROM " + schema + "." + table + " A inner join (select * from replication_manager_schema.table_chunk WHERE chunkId=? ) B on " + wherePredicate + " GROUP BY chunkId HAVING chunkId IS NOT NULL"
	stmt, err := Conn.Prepare(query)

	if err != nil {
		return cluster.checksumFailed(master, t, schema, table, fmt.Sprintf("ERROR: Could not prepare chunck %s %s", query, err))
	}
	defer stmt.Close()
	tm.TableChunksCount = int64(len(chunks))
	master.DictTables.Set(schema+"."+table, tm)
	for i, chunk := range chunks {
		if cluster.checksumCancel.Load() != cancelGen {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Checksum table %s.%s cancelled at chunk %d/%d", schema, table, i, len(chunks))
			tm.TableSync = "NA"
			master.DictTables.Set(schema+"."+table, tm)
			return "NA"
		}
		tm.TableChunksCurrent = int64(i)
		master.DictTables.Set(schema+"."+table, tm)
		_, err := stmt.Exec(chunk.ChunkId)
		if err != nil {
			return cluster.checksumFailed(master, t, schema, table, fmt.Sprintf("ERROR: Could not process chunck %s %s", query, err))
		}
		/*
			slave := cluster.GetFirstWorkingSlave()
			if slave != nil {
				if slave.GetReplicationDelay() > 5 {
					time.Sleep(time.Duration(slave.GetReplicationDelay()) * time.Second)
				}
			}*/
	}
	// the replicas apply every chunk before the chunks are compared: the master's position read
	// live now, waited for with no timer (waitReplicaReachTarget)
	if err := cluster.checksumWaitReplicas(master, schema, table, cancelGen); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Checksum table %s.%s not compared: %s", schema, table, err)
		tm.TableSync = "NA"
		master.DictTables.Set(schema+"."+table, tm)
		return "NA"
	}
	// check slave result
	masterChecksums, logs, err := dbhelper.GetTableChecksumResult(master.Conn)
	cluster.LogSQL(logs, err, master.URL, "CheckTableChecksum", config.LvlDbg, "GetTableChecksumResult")
	allslavecheckok := true
	for _, s := range cluster.slaves {
		slaveChecksums, logs, err := dbhelper.GetTableChecksumResult(s.Conn)
		cluster.LogSQL(logs, err, s.URL, "CheckTableChecksum", config.LvlDbg, "GetTableChecksumResult")
		checkok := true
		// Empty the chunks in Errors
		if s.DictTables == nil {
			s.DictTables = dbhelper.NewTablesMap()
		}
		ts := s.DictTables.Get(schema + "." + table)
		if ts == nil {
			// The replica's dictionary has not seen this table yet: keep the
			// chunk errors in a fresh entry so that a repair can use them.
			ts = &dbhelper.Table{TableSchema: schema, TableName: table}
		}
		ts.TableChunksError = nil
		var freshErrors []dbhelper.Chunk
		for _, chunk := range masterChecksums {
			if chunk.ChunkCheckSum != slaveChecksums[chunk.ChunkId].ChunkCheckSum {
				checkok = false
				allslavecheckok = false
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Checksum table failed chunks %d %s.%s %s", chunk.ChunkId, schema, table, s.URL)
				freshErrors = append(freshErrors, chunk)
				s.IsDataDiverge = true
			}
		}
		if !checkok {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Checksum table failed %s.%s %s", schema, table, s.URL)
		}
		ts.TableChunksError = freshErrors // atomic swap: either full new list or nil
		s.DictTables.Set(schema+"."+table, ts)
	} // End for each slave
	return cluster.checksumSetResult(master, tm, schema, table, allslavecheckok)
}

// checksumSetResult records the result of a checksum that compared its chunks: OK when every
// replica matched, ER otherwise. A result closes WARN0342 for the table (#2465).
func (cluster *Cluster) checksumSetResult(master *ServerMonitor, tm *dbhelper.Table, schema string, table string, same bool) string {
	if same {
		tm.TableSync = "OK"
	} else {
		tm.TableSync = "ER"
	}
	master.DictTables.Set(schema+"."+table, tm)
	cluster.checksumFailures.Delete(schema + "." + table)
	return tm.TableSync
}

// checksumFailed ends the checksum of schema.table NA for a technical reason (a connection, a
// statement of the checksum that failed): logged, and kept so that WARN0342 says it, in the
// schema domain, until the next checksum of the table gives a result (F7: a broken checksum is
// a state, not only a log line). Not for a cancel, a replica that cannot be waited for, an
// ignored table or one without a primary key (#2465).
func (cluster *Cluster) checksumFailed(master *ServerMonitor, t *dbhelper.Table, schema string, table string, reason string) string {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Checksum table %s.%s failed: %s", schema, table, reason)
	t.TableSync = "NA"
	master.DictTables.Set(schema+"."+table, t)
	cluster.checksumFailures.Store(schema+"."+table, reason)
	return "NA"
}

// assertChecksumFailureStates raises WARN0342 in the schema state machine, tick after tick, for
// each table whose last checksum failed (checksumFailed). A table gone from the master's
// dictionary is forgotten: the map holds at most one entry per table (F4).
func (cluster *Cluster) assertChecksumFailureStates() {
	master := cluster.GetMaster()
	cluster.checksumFailures.Range(func(k, v any) bool {
		key := k.(string)
		if master == nil || master.DictTables == nil || master.DictTables.Get(key) == nil {
			cluster.checksumFailures.Delete(key)
			return true
		}
		if cluster.SchemaStateMachine != nil {
			cluster.SchemaStateMachine.AddState("WARN0342@"+key, state.State{ErrType: "WARNING", ErrKey: "WARN0342",
				ErrDesc: fmt.Sprintf(clusterError["WARN0342"], key, v.(string)), ErrFrom: "SCHEMA"})
		}
		return true
	})
}

// checksumWaitTurn runs at each turn of a checksum's wait for a replica, replaced in tests.
var checksumWaitTurn = func(sl *ServerMonitor) {}

// checksumWaitReplicas waits for every replica of the checksum taking part (not failed, its
// replication not broken when the wait starts) to reach master's position read live now, with
// no timer (waitReplicaReachTarget: it ends on the replica's threads stopped or in error, never
// on a still position). It ends early when the master changed, the cluster stops, or an operator
// cancelled the checksum (CancelTableChecksum, a cancel generation other than cancelGen). WARN0086
// names the replica waited for, how long, its applied and read positions. The error names the
// replica and the reason; nil once all reached the position (#2465).
func (cluster *Cluster) checksumWaitReplicas(master *ServerMonitor, schema string, table string, cancelGen uint64) error {
	target, err := master.ReadReplicationTarget()
	if err != nil {
		return fmt.Errorf("could not read the position of %s to wait for the replicas: %w", master.URL, err)
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Checksum table %s.%s: waiting for the replicas to reach %s", schema, table, target)
	for _, s := range cluster.slaves {
		if s == nil || s.IsFailed() || s.IsReplicationBroken() {
			continue
		}
		url := s.URL
		start := time.Now()
		stop := ""
		var seen []*ServerMonitor
		reached, err := cluster.waitReplicaReachTarget(url, target, func(sl *ServerMonitor) bool {
			switch cur := cluster.GetMaster(); {
			case cluster.exit.Load():
				stop = "the cluster is stopping"
			case cluster.checksumCancel.Load() != cancelGen:
				stop = "cancelled by an operator"
			case cur == nil || cur.URL != master.URL:
				stop = "the master changed"
			}
			if stop != "" {
				return false
			}
			desc := fmt.Sprintf("table %s.%s, waiting for %s, applied %s, read %s, target %s", schema, table,
				time.Since(start).Round(time.Second), sl.AppliedPosition(), sl.ReadPosition(), target)
			sl.checksumWait.Store(&desc)
			seen = append(seen, sl)
			checksumWaitTurn(sl)
			return true
		})
		for _, sl := range seen {
			sl.checksumWait.Store(nil)
		}
		switch {
		case err != nil:
			return fmt.Errorf("replica %s cannot be waited for: %w", url, err)
		case stop != "":
			return fmt.Errorf("stopped waiting for replica %s: %s", url, stop)
		case !reached:
			return fmt.Errorf("replica %s is gone", url)
		}
	}
	return nil
}

// checkChecksumWait raises WARN0086 tick after tick while a table checksum waits for server.
func (server *ServerMonitor) checkChecksumWait() {
	desc := server.checksumWait.Load()
	if desc == nil {
		return
	}
	cluster := server.ClusterGroup
	cluster.SetState("WARN0086", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0086"], server.URL, *desc), ErrFrom: "MON", ServerUrl: server.URL})
}

// CancelTableChecksum cancels the table checksums running: each ends NA before its next chunk or
// at its next wait turn for a replica (30 s at most), and a loop over the tables stops. A
// checksum started after the cancel runs (#2465).
func (cluster *Cluster) CancelTableChecksum() {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "API receive cancel table checksum")
	cluster.checksumCancel.Add(1)
}

// checksumRepairChunkSQL is the repair of one chunk of schema.table that differs on a replica, in
// one transaction on the master, logged in row format: the chunk's rows copied aside, deleted,
// written back, so that every replica receives them again. The copy aside is created LIKE the
// table, its primary key with it: CREATE ... AS SELECT made a table without one, which
// innodb_force_primary_key refuses (1173), and the repair stopped at its first chunk (#2465).
func checksumRepairChunkSQL(schema string, table string, cond string) []string {
	return []string{
		"START TRANSACTION",
		"CREATE OR REPLACE TEMPORARY TABLE tmp_repair LIKE " + schema + "." + table,
		"INSERT INTO tmp_repair SELECT * FROM " + schema + "." + table + " A WHERE  " + cond + " FOR UPDATE",
		// Multi-table DELETE form: the chunk condition is built with A.-qualified
		// predicates, and single-table DELETE only accepts an alias on MariaDB >= 11.6
		// (MDEV-33988; backport to LTS refused in MDEV-37227). DELETE A FROM ... A works
		// everywhere.
		"DELETE A FROM " + schema + "." + table + " A WHERE  " + cond,
		"INSERT INTO " + schema + "." + table + " SELECT * FROM  tmp_repair",
		"COMMIT",
	}
}

// RepairTableChecksum rewrites on the master the chunks of schema.table that differ on a
// replica (from the last checksum), then checksums the table again. It runs on one pinned
// connection: its session settings, its transaction and its temporary table hold on it. A
// statement that fails rolls the chunk back and ends the table NA with WARN0342 (#2465).
func (cluster *Cluster) RepairTableChecksum(schema string, table string) {
	master := cluster.GetMaster()
	if master == nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Repair table %s.%s, master not discovered", schema, table)
		return
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Repair table %s.%s %s", schema, table, master.URL)
	failed := func(reason string) {
		if master.DictTables != nil {
			if t := master.DictTables.Get(schema + "." + table); t != nil {
				cluster.checksumFailed(master, t, schema, table, "repair: "+reason)
				return
			}
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Repair table %s.%s failed: %s", schema, table, reason)
	}
	db, err := master.GetNewDBConn()
	if err != nil {
		failed(fmt.Sprintf("connection: %s", err))
		return
	}
	defer db.Close()
	ctx := context.Background()
	Conn, err := db.Connx(ctx)
	if err != nil {
		failed(fmt.Sprintf("connection: %s", err))
		return
	}
	defer Conn.Close()

	Conn.ExecContext(ctx, "SET SESSION TRANSACTION ISOLATION LEVEL REPEATABLE READ")
	Conn.ExecContext(ctx, "SET SESSION binlog_format = 'ROW'")
	Conn.ExecContext(ctx, "SET SESSION FOREIGN_KEY_CHECKS = 0")
	Conn.ExecContext(ctx, "USE "+schema)

	for _, s := range cluster.slaves {
		if s.DictTables == nil {
			continue
		}
		ts := s.DictTables.Get(schema + "." + table)
		// Reset the master table dictionary to reflect the new unkown sync status
		if ts != nil && len(ts.TableChunksError) > 0 {
			if master.DictTables != nil {
				if t := master.DictTables.Get(schema + "." + table); t != nil {
					t.TableSync = ""
					master.DictTables.Set(schema+"."+table, t)
				}
			}
			for i, chunk := range ts.TableChunksError {
				for _, query := range checksumRepairChunkSQL(schema, table, chunk.ChunkRangeCondition) {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Repair chunk %d/%d %s", i, len(ts.TableChunksError), query)
					if _, err = Conn.ExecContext(ctx, query); err != nil {
						Conn.ExecContext(ctx, "ROLLBACK")
						failed(fmt.Sprintf("chunk %d: %s: %s", i, query, err))
						return
					}
				}
			}
			//  Empry the slice of chunk errors
			ts.TableChunksError = ts.TableChunksError[:0]
			s.DictTables.Set(schema+"."+table, ts)
		} // if chunks in error
	} // for all slaves
	cluster.CheckTableChecksum(schema, table)
}

func (cluster *Cluster) RepairAllTableChecksum() {
	master := cluster.GetMaster()
	if master == nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Repair all tables, master not discovered")
		return
	}
	for _, t := range master.GetTables() {
		cluster.RepairTableChecksum(t.TableSchema, t.TableName)
	}
	cluster.ChecksumSetResultOnSlave()
}

func (cluster *Cluster) RepairOneTableChecksum(schema string, table string) {
	cluster.RepairTableChecksum(schema, table)
	cluster.ChecksumSetResultOnSlave()
}

// ChecksumCleanResult marks waiting (WA) the tables of schema ("" every table) a checksum loop is
// about to process, unless a checksum is already running.
func (cluster *Cluster) ChecksumCleanResult(schema string) {
	if cluster.ChecksumIsRunning() {
		return
	}
	master := cluster.GetMaster()
	if master == nil || master.DictTables == nil {
		return
	}
	for _, t := range master.GetTables() {
		if schema != "" && t.TableSchema != schema {
			continue
		}
		tm := master.DictTables.Get(t.TableSchema + "." + t.TableName)
		if tm == nil {
			// Not in the dictionary yet: CheckTableChecksum skips it.
			continue
		}
		tm.TableSync = "WA"
		master.DictTables.Set(t.TableSchema+"."+t.TableName, tm)
	}
}

// ChecksumSetResultOnSlave affect IsDataDiverge to all nodes
func (cluster *Cluster) ChecksumSetResultOnSlave() {
	for _, s := range cluster.Servers {
		s.SetDataDiverge()
	}
}

// ChecksumIsRunning is true while a table checksum or a loop over the tables runs in this
// process. Counted, not read from the tables' status: a status saved running or waiting by an
// earlier process, or left waiting by a loop that never reached the table, kept it true for good
// and no later run reset the results (#2465).
func (cluster *Cluster) ChecksumIsRunning() bool {
	return cluster.checksumRunning.Load() > 0
}

// CheckSameServerID Check against the servers that all server id are differents
func (cluster *Cluster) CheckSameServerID() {
	for _, s := range cluster.Servers {
		if s.IsFailed() {
			continue
		}
		for _, sothers := range cluster.Servers {
			if sothers.IsFailed() || s.URL == sothers.URL {
				continue
			}
			if s.ServerID == sothers.ServerID {
				cluster.SetState("WARN0087", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["WARN0087"], s.URL, sothers.URL), ErrFrom: "MON", ServerUrl: s.URL})

			}
		}
	}
}

func (cluster *Cluster) IsSameWsrepUUID() bool {
	if cluster.GetTopology() != config.TopoMultiMasterWsrep {
		return true
	}
	for _, s := range cluster.Servers {
		// if server is failed or ignored, skip comparison
		if s.IsFailed() || s.IsIgnored() {
			continue
		}

		for _, sothers := range cluster.Servers {
			// if other server is failed or ignored, skip comparison
			if sothers.IsFailed() || s.URL == sothers.URL || sothers.IsIgnored() {
				continue
			}
			// a node not read yet has no UUID, a node joining or in SST is not Primary and
			// may report the all-zero UUID: only two Primary components can be a split
			if !wsrepClusterUUIDKnown(s) || !wsrepClusterUUIDKnown(sothers) {
				continue
			}
			// two clusters take writes neither sees: an error, not a risk
			if s.Status.Get("WSREP_CLUSTER_STATE_UUID") != sothers.Status.Get("WSREP_CLUSTER_STATE_UUID") {
				cluster.SetState("ERR00083", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00083"], s.URL, s.Status.Get("WSREP_CLUSTER_STATE_UUID"), sothers.URL, sothers.Status.Get("WSREP_CLUSTER_STATE_UUID")), ErrFrom: "MON", ServerUrl: s.URL})
				return false
			}
		}
	}
	return true
}

// wsrepClusterUUIDKnown: the node is in a Primary component with a real cluster UUID.
func wsrepClusterUUIDKnown(s *ServerMonitor) bool {
	return wsrepUUIDKnown(s.Status.Get("WSREP_CLUSTER_STATE_UUID")) && s.HasWsrepPrimary()
}

// wsrepUUIDKnown: a real cluster state UUID; a node not read yet has none, and one joining or in
// its state transfer may report the all-zero one.
func wsrepUUIDKnown(u string) bool {
	return u != "" && u != "00000000-0000-0000-0000-000000000000"
}

func (cluster *Cluster) IsNotHavingMySQLErrantTransaction() bool {
	master := cluster.GetMaster()
	if master == nil /*|| master.State == stateFailed */ {
		// disable check if master is crashed as the slave can get more GTID events and so slave GTID is not ubset of masetr GTID
		return true
	}
	if !master.HasMySQLGTID() {
		return true
	}
	if !cluster.Conf.RplCheckErrantTrx {
		return true
	}
	master_uuid := master.Variables.Get("SERVER_UUID")
	mastergtidvectors := strings.Split(master.Variables.Get("GTID_EXECUTED"), ",")
	mastergtidvectorstrim := make([]string, 0)
	for _, vector := range mastergtidvectors {
		if !strings.Contains(vector, master_uuid) {
			mastergtidvectorstrim = append(mastergtidvectorstrim, vector)
		}
	}
	mastergtid := strings.Join(mastergtidvectorstrim, ",")
	for _, s := range cluster.slaves {
		if s.IsFailed() || s.IsIgnored() {
			continue
		}
		slavegtidvectors := strings.Split(s.Variables.Get("GTID_EXECUTED"), ",")
		slavegtidvectorstrim := make([]string, 0)
		for _, vector := range slavegtidvectors {
			if !strings.Contains(vector, master_uuid) {
				slavegtidvectorstrim = append(slavegtidvectorstrim, vector)
			}
		}
		slavegtid := strings.Join(slavegtidvectorstrim, ",")

		//	hasErrantTrx, _, _ := dbhelper.HaveErrantTransactions(s.Conn, cluster.master.Variables.Get("GTID_EXECUTED"), s.Variables.Get("GTID_EXECUTED"))
		hasErrantTrx, query, _ := dbhelper.HaveErrantTransactions(s.Conn, mastergtid, slavegtid, cluster.dbConnectTimeout())
		if hasErrantTrx {
			cluster.SetState("WARN0091", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["WARN0091"], s.URL) + " " + query, ErrFrom: "MON", ServerUrl: s.URL})
			return false
		}
	}
	return true
}

func (cluster *Cluster) CheckCredentialRotation() {
	if cluster.inConnectVault {
		return
	}
	cluster.inConnectVault = true
	defer func() { cluster.inConnectVault = false }()
	if cluster.HasReplicationCredentialsRotation() {
		//cluster.LogModulePrintf(cluster.Conf.Verbose,config.ConstLogModGeneral,LvlInfo, "TEST checkReplicationCredentialsRotation")
		cluster.SetClusterReplicationCredentialsFromConfig()
		for _, slave := range cluster.slaves {
			ss, err := slave.GetSlaveStatus(slave.ReplicationSourceName)
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "No replication channel %s on slave %s : %s", slave.ReplicationSourceName, slave.URL, err)
			}
			slave.SetReplicationCredentialsRotation(ss)
		}
	}
	if cluster.HasMonitoringCredentialsRotation() {
		//cluster.LogModulePrintf(cluster.Conf.Verbose,config.ConstLogModGeneral,LvlInfo, "TEST checkCredentialsRotation")
		cluster.SetClusterMonitorCredentialsFromConfig()
		cluster.SetDbServersMonitoringCredential(cluster.Conf.Secrets.Get("db-servers-credential").Value)
	}
	if cluster.HasProxyCredentialsRotation() {
		cluster.SetClusterProxyCredentialsFromConfig()
		if cluster.Conf.ProxysqlOn {
			cluster.SetProxyServersCredential(cluster.GetProxysqlUser()+":"+cluster.Conf.Secrets.Get("proxysql-password").Value, config.ConstProxySqlproxy)
		}
		if cluster.Conf.MdbsProxyOn {
			cluster.SetProxyServersCredential(cluster.Conf.Secrets.Get("shardproxy-credential").Value, config.ConstProxySpider)
		}

	}

}

func (cluster *Cluster) CheckCanSaveDynamicConfig() {
	if cluster.Conf.SecretKey == nil && cluster.GetConf().ConfRewrite {
		cluster.SetState("ERR00090", state.State{ErrType: "WARNING", ErrDesc: clusterError["ERR00090"], ErrFrom: "CLUSTER"})
	}
}

func (cluster *Cluster) CheckIsOverwrite() {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Check overwrite conf path : %s\n", cluster.Conf.WorkingDir+"/"+cluster.Name)
	if _, err := os.Stat(cluster.Conf.WorkingDir + "/" + cluster.Name + "/overwrite.toml"); !os.IsNotExist(err) {
		input, err := os.ReadFile(cluster.Conf.WorkingDir + "/" + cluster.Name + "/overwrite.toml")
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Cannot read config file %s : %s", cluster.Conf.WorkingDir+"/"+cluster.Name+"/overwrite.toml", err)
			return
		}

		lines := strings.Split(string(input), "\n")
		for i, line := range lines {
			if i == 1 {
				line = strings.ReplaceAll(line, " ", "")
				if line != "" {
					cluster.SetState("WARN0102", state.State{ErrType: "WARNING", ErrDesc: clusterError["WARN0102"], ErrFrom: "CLUSTER"})
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Check overwrite is not empty line %d : %s\n", i, line)
				} else {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Check overwrite is empty line %d : %s\n", i, line)
				}

			}
			//cluster.SetState("WARN0102", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0102"]), ErrFrom: "CLUSTER"})
		}
	}
}

func (cluster *Cluster) CheckInjectConfig() {
	filePath := cluster.Conf.WorkingDir + "/.pull/" + cluster.Name + "/inject.toml"

	if fileInfo, err := os.Stat(filePath); !os.IsNotExist(err) {
		//if empty, nothing to extract
		if fileInfo.Size() == 0 {
			return
		} else {
			data, err := os.ReadFile(filePath)
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Cannot read config file %s : %s", filePath, err)
				return
			}
			cluster.applyInjectConfig(data)
			//then we can erase data from inject.toml file
			file, _ := os.OpenFile(filePath, os.O_WRONLY|os.O_TRUNC, 0644)
			err = file.Truncate(0)
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Cannot truncate config file after extraction %s : %s", filePath, err)
			}
			file.Close()
		}
	}
}

func (cluster *Cluster) CheckDefaultUser(i bool) {
	creds := make([]string, 0)
	if cluster.GetAPIUsers()["admin"].Password == "repman" {
		creds = append(creds, "admin")
	}
	if cluster.GetAPIUsers()["dba"].Password == "repman" {
		creds = append(creds, "dba")
	}
	out := strings.Join(creds, ",")
	if out != "" {
		if i {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, fmt.Sprintf(clusterError["WARN0108"], out))
		}
		cluster.SetState("WARN0108", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0108"], out), ErrFrom: "CLUSTER"})
	}
}

type TresholdStat struct {
	Node     string
	Avail    int64
	Treshold int64
}

func (cluster *Cluster) CheckOpenSVCTresholds() {
	if cluster.Conf.ProvOrchestrator != "opensvc" {
		return
	}

	nodestats, _ := cluster.GetOpenSVCStats()
	if len(nodestats) == 0 {
		return
	}

	overmem := make([]TresholdStat, 0)
	overswap := make([]TresholdStat, 0)

	for _, ns := range nodestats {
		if ns.Stats.MemAvail < ns.MinAvailMem {
			overmem = append(overmem, TresholdStat{
				Node:     ns.Node,
				Avail:    ns.Stats.MemAvail,
				Treshold: ns.MinAvailMem,
			})
		}

		if ns.Stats.SwapAvail < ns.MinAvailSwap {
			overswap = append(overswap, TresholdStat{
				Node:     ns.Node,
				Avail:    ns.Stats.SwapAvail,
				Treshold: ns.MinAvailSwap,
			})
		}
	}

	if len(overmem) > 0 {
		cluster.SetState("WARN0150", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0150"], overmem), ErrFrom: "CLUSTER"})
	}
	if len(overswap) > 0 {
		cluster.SetState("WARN0151", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0151"], overswap), ErrFrom: "CLUSTER"})
	}
}

func (cluster *Cluster) CheckOnPremiseSSHKey() {
	if !cluster.Conf.OnPremiseSSH || cluster.HaveSSHKeyChecked {
		return
	}
	key := cluster.OnPremiseGetSSHKey()
	if _, err := os.Stat(key); os.IsNotExist(err) {
		cluster.SetState("WARN0169", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0169"], key), ErrFrom: "CHECK"})
	}
	cluster.HaveSSHKeyChecked = true
}

// CheckOnPremiseSSHConnect checks that every database and proxy host answers the on-premise SSH
// connection, authentication included, when on-premise SSH is enabled: dbjobs and the config push
// depend on it (WARN0178). It runs in the monitoring tick, so the hosts are checked together, each
// within db-servers-connect-timeout (OnPremiseSSHRun bounds the handshake too: a host that accepted
// the TCP connection and never answered held the tick for good): the tick waits at most that long,
// whatever the number of hosts.
func (cluster *Cluster) CheckOnPremiseSSHConnect() {
	if !cluster.Conf.OnPremiseSSH || cluster.IsInFailover() {
		return
	}
	if cluster.Conf.ProvOrchestrator != "onpremise" && cluster.Conf.ProvOrchestrator != "local" && cluster.Conf.ProvOrchestrator != "" {
		return
	}
	type sshTarget struct{ url, host string }
	var targets []sshTarget
	for _, srv := range cluster.Servers {
		if srv != nil {
			targets = append(targets, sshTarget{srv.URL, srv.Host})
		}
	}
	for _, prx := range cluster.Proxies {
		if prx != nil {
			targets = append(targets, sshTarget{prx.GetURL(), prx.GetHost()})
		}
	}
	errs := make([]error, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Add(1)
		go func(i int, host string) {
			defer wg.Done()
			_, errs[i] = cluster.OnPremiseSSHRun(host)
		}(i, t.host)
	}
	wg.Wait()
	var failed []string
	for i, t := range targets {
		if errs[i] != nil {
			failed = append(failed, t.url+": "+errs[i].Error())
		}
	}
	if len(failed) > 0 {
		cluster.ConfigStateMachine.AddState("WARN0178", state.State{ErrType: "WARNING", ErrKey: "WARN0178", ErrDesc: fmt.Sprintf(clusterError["WARN0178"], len(failed), strings.Join(failed, "\n")), ErrFrom: "CHECK"})
	}
}

func (cluster *Cluster) CheckConfiguratorPrerequisites() {
	if !cluster.Conf.ProvDBConfig {
		return
	}
	// On-premise needs scheduler + SSH for dbjobs to run
	// OpenSVC/K8s run dbjobs inside containers — no scheduler or SSH needed
	if cluster.Conf.ProvOrchestrator == "onpremise" || cluster.Conf.ProvOrchestrator == "local" || cluster.Conf.ProvOrchestrator == "" {
		if !cluster.Conf.MonitorScheduler {
			cluster.SetState("WARN0170", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0170"], "monitoring-scheduler is disabled — dbjobs cannot run"), ErrFrom: "CHECK"})
		} else if !cluster.Conf.SchedulerJobsSSH {
			cluster.SetState("WARN0170", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0170"], "scheduler-jobs-ssh is disabled — dbjobs cannot reach database servers"), ErrFrom: "CHECK"})
		} else if !cluster.Conf.OnPremiseSSH {
			cluster.SetState("WARN0170", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0170"], "onpremise-ssh is disabled — cannot connect to database servers"), ErrFrom: "CHECK"})
		}
	}
}

func (cluster *Cluster) CheckDBCredentials() {
	// This check is to prevent invalid credentials configuration
	// when both users are the same but passwords are different
	// which would lead to a non working replication
	if cluster.GetDbUser() == cluster.GetRplUser() && cluster.GetDbPass() != cluster.GetRplPass() {
		cluster.SetState("ERR00101", state.State{ErrType: "ERROR", ErrDesc: config.ClusterError["ERR00101"], ErrFrom: "CLUSTER"})
	}
}

func (cluster *Cluster) CheckJobsVersion() {
	if cluster.Conf.ProvOrchestrator != "opensvc" {
		return
	}

	for _, server := range cluster.Servers {
		server.CheckJobsVersion()
	}
}

func (cluster *Cluster) JobsCheckSchedulerTable() {
	for _, server := range cluster.Servers {
		if server.IsPostgreSQLHost() {
			// no jobs table on PostgreSQL: its sidecar is driven through the API
			continue
		}
		err := server.JobsCheckSchedulerTable()
		if err != nil {
			cluster.SetState("WARN0153", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0153"], server.URL, err), ErrFrom: "CLUSTER"})
		}
	}
}

// CheckOrchestratorResolved opens ERR00148 (config domain, cluster level) while prov-orchestrator
// names neither an [orchestrator.<name>] block nor a type: the cluster loads, monitors, and has
// no provisioning action until someone names an orchestrator (ORCHESTRATOR_INTERFACE.md 3.4).
// Checked every tick (a string compare): the state closes on the first tick it resolves.
func (cluster *Cluster) CheckOrchestratorResolved() {
	if cluster.Conf == nil || cluster.Conf.ProvOrchestratorName != "" || config.IsOrchestratorType(cluster.Conf.ProvOrchestrator) {
		return
	}
	cluster.ConfigStateMachine.AddState("ERR00148", state.State{ErrType: config.LvlErr, ErrKey: "ERR00148",
		ErrDesc: fmt.Sprintf(clusterError["ERR00148"], cluster.Name, cluster.Conf.ProvOrchestrator), ErrFrom: "CONF"})
}

// CheckSecretsWithheld raises ERR00151 while a config file the last saves wrote left a secret
// out: it could not be encrypted (no key, monitoring-key-path) and is never written in clear (F9).
// The config domain, the settings named, never a value (F10); it closes at the first save that
// writes them all, encrypted.
func (cluster *Cluster) CheckSecretsWithheld() {
	keys := cluster.secretsWithheld.Keys()
	if len(keys) == 0 || cluster.ConfigStateMachine == nil {
		return
	}
	cluster.ConfigStateMachine.AddState("ERR00151", state.State{ErrType: config.LvlErr, ErrKey: "ERR00151",
		ErrDesc: fmt.Sprintf(clusterError["ERR00151"], strings.Join(keys, ", ")), ErrFrom: "CONF"})
}

func (cluster *Cluster) CheckGlobalDeprecatedKeys() {
	gkeys := cluster.GetGlobalDeprecatedKeys()
	if len(gkeys) > 0 {
		cluster.ConfigStateMachine.AddState("WARN0159", state.State{ErrType: "WARNING", ErrKey: "WARN0159", ErrDesc: fmt.Sprintf(clusterError["WARN0159"], strings.Join(gkeys, ",")), ErrFrom: "CLUSTER"})
	}
}

func (cluster *Cluster) CheckClusterDeprecatedKeys() {
	dkeys := cluster.GetDeprecatedKeys()
	if len(dkeys) > 0 {
		cluster.ConfigStateMachine.AddState("WARN0160", state.State{ErrType: "WARNING", ErrKey: "WARN0160", ErrDesc: fmt.Sprintf(clusterError["WARN0160"], cluster.Name, strings.Join(dkeys, ",")), ErrFrom: "CLUSTER"})
	}
}

// CheckJobsExecRemoteIgnored raises WARN0279 when scheduler-jobs-exec-remote lists a
// task it can not force remote (#2116): the task runs where it always runs, and the
// operator learns it from the config state rather than from a job that is not remote.
func (cluster *Cluster) CheckJobsExecRemoteIgnored() {
	ignored, allowed := cluster.Conf.JobsExecRemoteIgnored()
	if len(ignored) > 0 {
		cluster.ConfigStateMachine.AddState("WARN0279", state.State{ErrType: "WARNING", ErrKey: "WARN0279", ErrDesc: fmt.Sprintf(clusterError["WARN0279"], strings.Join(ignored, ","), strings.Join(allowed, ",")), ErrFrom: "CONF"})
	}
}

func (cluster *Cluster) CheckClusterServiceAgents() {
	if cluster.Conf.ProvOrchestrator != "opensvc" {
		return
	}

	for _, server := range cluster.Servers {
		if !server.HasProvisionCookie() {
			continue
		}
		if err := server.GetWorkingOrchestratorNode(); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlDbg, "Cannot refresh working agent for server %s: %s", server.URL, err)
			continue
		}
		if wa := server.GetWorkingAgent(); wa != "" && wa != server.Agent {
			cluster.SetState("WARN0161", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0161"], server.URL, server.Agent, wa), ErrFrom: "CLUSTER", ServerUrl: server.URL})
		}
	}

	for _, prx := range cluster.Proxies {
		if !prx.HasProvisionCookie() {
			continue
		}
		if err := prx.GetWorkingOrchestratorNode(); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlDbg, "Cannot refresh working agent for proxy %s: %s", prx.GetURL(), err)
			continue
		}
		if wa := prx.GetWorkingAgent(); wa != "" && wa != prx.GetAgent() {
			cluster.SetState("WARN0162", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0162"], prx.GetURL(), prx.GetAgent(), wa), ErrFrom: "CLUSTER", ServerUrl: prx.GetURL()})
		}
	}
}

func (cluster *Cluster) CheckHasFailCertLoadP12() {
	if cluster.Conf.ProvOrchestrator != "opensvc" {
		return
	}

	if cluster.openSVCCertFailed() {
		cluster.GetStateMachine().PreserveState("WARN0099")
	}
}

func (cluster *Cluster) CheckDisksUsage() {
	if !cluster.Conf.BackupCheckFreeSpace {
		return
	}

	reducePolicy := ""

	if cluster.Conf.BackupRestic {
		reducePolicy = "Considering reducing restic keep-* policies to save disk space."
	}

	overThreshold := cluster.getOverThresholdBackupPaths(float64(cluster.Conf.BackupDiskTresholdWarn), float64(cluster.Conf.BackupDiskTresholdCrit))
	for level, statlist := range overThreshold {
		switch level {
		case "critical":
			cluster.SetState("WARN0140", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0140"], reducePolicy, statlist, cluster.Conf.BackupDiskTresholdCrit), ErrFrom: "JOB"})
		case "warning":
			cluster.SetState("WARN0139", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0139"], statlist, cluster.Conf.BackupDiskTresholdWarn), ErrFrom: "JOB"})
		}
	}
}

// getOverThresholdBackupPaths checks disk usage only for paths this cluster
// actually uses for backup storage (see GetBackupDiskPaths), rather than
// every mount tracked in the shared DiskStatManager. The manager is shared
// across all clusters and, on containerized hosts, accumulates bind mounts
// (e.g. /etc/hostname, /etc/resolv.conf) that are unrelated to backups but
// would otherwise be reported as over-threshold "backup partitions".
// Multiple backup paths that resolve to the same underlying filesystem are
// deduplicated so a single full partition doesn't produce repeated alerts.
// Identity is the resolved stat's own Path (the mount/directory the stat was
// recorded under, see DiskStatManager.UpdateStat), not the usage numbers -
// two distinct filesystems can easily report identical totals/usage.
func (cluster *Cluster) getOverThresholdBackupPaths(warn, crit float64) map[string][]misc.DiskUsagePercentage {
	overThreshold := make(map[string][]misc.DiskUsagePercentage)
	seen := make(map[string]bool)

	for _, path := range cluster.GetBackupDiskPaths() {
		stat, err := cluster.GetDiskStat(path)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlDbg, "Cannot get disk stat for backup path %s: %s", path, err)
			continue
		}

		if seen[stat.Path] {
			continue
		}
		seen[stat.Path] = true

		if stat.UsedPercent > crit {
			overThreshold["critical"] = append(overThreshold["critical"], misc.DiskUsagePercentage{Path: path, UsedPercent: stat.UsedPercent})
		} else if stat.UsedPercent > warn {
			overThreshold["warning"] = append(overThreshold["warning"], misc.DiskUsagePercentage{Path: path, UsedPercent: stat.UsedPercent})
		}
	}

	return overThreshold
}

func (cluster *Cluster) CheckAllBackupEstimatedSize() {
	backupTypes := []string{"logical", "physical", "binlog"}
	for _, btype := range backupTypes {
		err := cluster.CheckEstimatedBackupSize(btype)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Estimated backup size check for %s backup: %s", btype, err)
		}
	}
}

func (cluster *Cluster) CheckEstimatedBackupSize(backtype string) error {
	if !cluster.Conf.BackupEstimateSize {
		return nil
	}

	bcksrv := cluster.GetBackupServer()
	if bcksrv == nil {
		bcksrv = cluster.GetMaster()
		if bcksrv == nil {
			return fmt.Errorf("No backup server or master server found for cluster %s", cluster.Name)
		}
	}

	diskstat, err := cluster.GetDiskStat(bcksrv.GetMyBackupDirectory())
	if err != nil {
		return err
	}

	// Estimate size if disk usage is over treshold and estimate size is enabled. For binlog we will always estimate size to 2GB

	free := diskstat.Free
	required := uint64(0)

	required, err = cluster.GetEstimatedBackupSize(backtype)
	if err != nil {
		return err
	}

	if free < required {
		switch backtype {
		case "logical":
			cluster.SetState("WARN0141", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0141"], cluster.Conf.BackupLogicalType, bcksrv.URL, diskstat.Path, humanize.Bytes(diskstat.Free), humanize.Bytes(required)), ErrFrom: "JOB", ServerUrl: bcksrv.URL})
		case "physical":
			cluster.SetState("WARN0142", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0142"], cluster.Conf.BackupPhysicalType, bcksrv.URL, diskstat.Path, humanize.Bytes(diskstat.Free), humanize.Bytes(required)), ErrFrom: "JOB", ServerUrl: bcksrv.URL})
		case "binlog":
			cluster.SetState("WARN0143", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["WARN0143"], bcksrv.URL, diskstat.Path, humanize.Bytes(diskstat.Free), humanize.Bytes(required)), ErrFrom: "JOB", ServerUrl: bcksrv.URL})
		}

		return fmt.Errorf("Not enough free space on %s for backup. Free: %s", diskstat.Path, humanize.Bytes(diskstat.Free))
	}

	return nil
}

func (cluster *Cluster) CheckNeedConfigFetch() {
	for _, srv := range cluster.Servers {
		if srv == nil {
			continue
		}
		if srv.IsIgnored() {
			continue
		}
		srv.CheckNeedConfigFetch()
	}
	for _, prx := range cluster.Proxies {
		if prx == nil {
			continue
		}
		if prx.IsIgnored() {
			continue
		}
		prx.CheckNeedConfigFetch()
	}
}

// CheckDummyConfigSendCookies checks all servers for dummy config send cookies and sends configs
func (cluster *Cluster) CheckDummyConfigSendCookies() {
	for _, srv := range cluster.Servers {
		if srv == nil {
			continue
		}
		if srv.IsIgnored() {
			continue
		}

		srv.ProcessDummyConfigSendCookie()
	}
}

// CheckRestartContainerCookies checks all servers for restart container cookies and processes them
func (cluster *Cluster) CheckRestartContainerCookies() {
	for _, srv := range cluster.Servers {
		if srv == nil {
			continue
		}

		if srv.HasRestartContainerCookie() {
			// Get the stored parameters
			nodeParam, ridParam := srv.GetRestartParams()

			if ridParam == RestartRidJobsContainer && !srv.IsDown() {
				running, err := srv.HasRunningDBJobs()
				if err != nil {
					cluster.SetState("WARN0165", state.State{
						ErrType:   "WARNING",
						ErrDesc:   fmt.Sprintf(clusterError["WARN0165"], srv.URL, fmt.Sprintf("unable to check running jobs: %s", err)),
						ErrFrom:   "JOB",
						ServerUrl: srv.URL,
					})
					continue
				}
				if running {
					cluster.SetState("WARN0165", state.State{
						ErrType:   "WARNING",
						ErrDesc:   fmt.Sprintf(clusterError["WARN0165"], srv.URL, "jobs still running"),
						ErrFrom:   "JOB",
						ServerUrl: srv.URL,
					})
					continue
				}
			}

			if cluster.Conf != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
					"Processing restart container cookie for server %s (node: %s, rid: %s)", srv.URL, nodeParam, ridParam)
			}
			// The restart runs in the background, never inside the monitor tick: its
			// generic path stops the server and waits for the monitor to see it Failed,
			// and the tick waits for every task it started (wg.Wait), so a restart run in
			// the tick froze the cluster's monitoring until the wait gave up, without
			// starting the server again. One restart at a time per server, keyed by URL:
			// the monitor may replace the server object while the restart waits, and a
			// guard on the object would then let the next tick start a second restart.
			if _, running := cluster.restartsRunning.LoadOrStore(srv.URL, struct{}{}); running {
				continue
			}
			go cluster.runRestartContainerCookie(srv, nodeParam, ridParam)
		}
	}
}

// runRestartContainerCookie runs the restart a restart container cookie asks for, in its own
// goroutine. RestartDatabaseService consumes the cookie and clears the parameters on
// success; on an error or a panic they are consumed here, so a failed restart is not
// retried at every tick. A panic is logged and never reaches the monitor (F2), and the
// guard is always released.
func (cluster *Cluster) runRestartContainerCookie(srv *ServerMonitor, nodeParam, ridParam string) {
	defer cluster.restartsRunning.Delete(srv.URL)
	failed := func(reason string) {
		if cluster.Conf != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr,
				"Failed to restart server %s: %s", srv.URL, reason)
		}
		// Delete cookie even on error to avoid infinite retries
		srv.DelRestartContainerCookie()
		srv.SetRestartParams("", "")
	}
	defer func() {
		if r := recover(); r != nil {
			stack := debug.Stack()
			if len(stack) > 4096 {
				stack = stack[:4096]
			}
			failed(fmt.Sprintf("internal error: %v\n%s", r, stack))
		}
	}()
	if err := cluster.RestartDatabaseService(srv, nodeParam, ridParam); err != nil {
		failed(err.Error())
	}
}

// CleanupRestartCookies removes any lingering restart container cookies and clears parameters at cluster startup
// This prevents unwanted restarts from old cookies that may have been left from previous runs
func (cluster *Cluster) CleanupRestartCookies() {
	restartCleanedCount := 0
	resticCleanedCount := 0
	for _, srv := range cluster.Servers {
		if srv == nil {
			continue
		}

		// Check if restart cookie exists
		if srv.HasRestartContainerCookie() {
			node, rid := srv.GetRestartParams()
			if cluster.Conf != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
					"Cleaning up lingering restart container cookie for server %s (node: %s, rid: %s)",
					srv.URL, node, rid)
			}

			// Delete the cookie
			srv.DelRestartContainerCookie()
			restartCleanedCount++
		}

		// Clear any stored parameters (whether cookie existed or not)
		srv.SetRestartParams("", "")
	}

	for _, srv := range cluster.Servers {
		if srv == nil {
			continue
		}
		if srv.HasWaitResticReseedCookie() {
			if cluster.Conf != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlInfo,
					"Cleaning up lingering restic reseed cookie for server %s", srv.URL)
			}
			srv.DelWaitResticReseedCookie()
			resticCleanedCount++
		}
	}

	if restartCleanedCount > 0 && cluster.Conf != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
			"Cleaned up %d restart container cookie(s) at cluster startup", restartCleanedCount)
	}
	if resticCleanedCount > 0 && cluster.Conf != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlInfo,
			"Cleaned up %d restic reseed cookie(s) at cluster startup", resticCleanedCount)
	}
}
