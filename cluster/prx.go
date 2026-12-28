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
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/proxies"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/misc"
)

// The base proxy, the proxy interface and a backend row are plugins/proxies' (proxy.go); the
// common code names them through these aliases.
type (
	Proxy         = proxies.Proxy
	DatabaseProxy = proxies.DatabaseProxy
	Backend       = proxies.Backend
)

type proxyList []DatabaseProxy

func (cluster *Cluster) newProxyList() error {
	cluster.Proxies = make([]DatabaseProxy, 0)

	if cluster.Conf.MxsHost != "" && cluster.Conf.MxsOn {
		for k, proxyHost := range strings.Split(cluster.Conf.MxsHost, ",") {
			// plugins/proxies/maxscale
			prx := cluster.newRegisteredProxy(config.ConstProxyMaxscale, k, proxyHost)
			if prx == nil {
				continue
			}
			cluster.AddProxy(prx)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlDbg, "New Maxscale proxy created: %s %s", prx.GetHost(), prx.GetPort())
		}
	}
	if cluster.Conf.HaproxyHosts != "" && cluster.Conf.HaproxyOn {
		for k, proxyHost := range strings.Split(cluster.Conf.HaproxyHosts, ",") {
			prx := cluster.newRegisteredProxy(config.ConstProxyHaproxy, k, proxyHost)
			if prx == nil {
				continue
			}
			cluster.AddProxy(prx)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlDbg, "New HA Proxy created: %s %s", prx.GetHost(), prx.GetPort())
		}
	}
	if cluster.Conf.ExtProxyVIP != "" && cluster.Conf.ExtProxyOn {
		for k, proxyHost := range strings.Split(cluster.Conf.ExtProxyVIP, ",") {
			prx := cluster.newRegisteredProxy(config.ConstProxyExternal, k, proxyHost)
			if prx == nil {
				continue
			}
			cluster.AddProxy(prx)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlDbg, "New external proxy created: %s %s", prx.GetHost(), prx.GetPort())
		}
	}
	if cluster.Conf.ProxysqlHosts != "" && cluster.Conf.ProxysqlOn {
		for k, proxyHost := range strings.Split(cluster.Conf.ProxysqlHosts, ",") {
			// plugins/proxies/proxysql
			prx := cluster.newRegisteredProxy(config.ConstProxySqlproxy, k, proxyHost)
			if prx == nil {
				continue
			}
			cluster.AddProxy(prx)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlDbg, "New ProxySQL proxy created: %s %s", prx.GetHost(), prx.GetPort())
		}
	}
	if cluster.Conf.ProxyJanitorHosts != "" {
		for k, proxyHost := range strings.Split(cluster.Conf.ProxyJanitorHosts, ",") {
			prx := cluster.newRegisteredProxy(config.ConstProxyJanitor, k, proxyHost)
			if prx == nil {
				continue
			}
			cluster.AddProxy(prx)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlDbg, "New ProxyJanitor proxy created: %s %s", prx.GetHost(), prx.GetPort())
		}
	}
	if cluster.Conf.MdbsProxyHosts != "" && cluster.Conf.MdbsProxyOn {
		for k, proxyHost := range strings.Split(cluster.Conf.MdbsProxyHosts, ",") {
			prx := cluster.newRegisteredProxy(config.ConstProxySpider, k, proxyHost)
			if prx == nil {
				continue
			}
			cluster.AddProxy(prx)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlDbg, "New MdbShardProxy proxy created: %s %s", prx.GetHost(), prx.GetPort())
		}
	}
	if cluster.Conf.SphinxHosts != "" && cluster.Conf.SphinxOn {
		for k, proxyHost := range strings.Split(cluster.Conf.SphinxHosts, ",") {
			// plugins/proxies/sphinx
			prx := cluster.newRegisteredProxy(config.ConstProxySphinx, k, proxyHost)
			if prx == nil {
				continue
			}
			cluster.AddProxy(prx)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlDbg, "New SphinxSearch proxy created: %s %s", prx.GetHost(), prx.GetPort())
		}
	}
	if cluster.Conf.MyproxyOn {
		if prx := cluster.newRegisteredProxy(config.ConstProxyMyProxy, 0, ""); prx != nil {
			cluster.AddProxy(prx)
		}
	}

	if cluster.Conf.RegistryConsul {
		if prx := cluster.newRegisteredProxy(config.ConstProxyConsul, 0, ""); prx != nil {
			cluster.AddProxy(prx)
		}
	}

	stagingList := strings.Split(cluster.Conf.StagingProxyHosts, ",")
	for _, pr := range cluster.Proxies {
		if pr != nil && slices.Contains(stagingList, pr.GetName()) {
			pr.SetStaging(true)
		}
	}

	// Mirrors newServerMonitor's server.CheckNeedConfigFetch() call
	// (cluster/srv.go) -- without this, a cluster started with
	// prov-proxy-start-fetch-config=false never gets the no-fetch cookie
	// seeded until an operator later toggles the setting through the API,
	// leaving proxies free to fetch config on start in the meantime.
	for _, pr := range cluster.Proxies {
		if pr != nil {
			pr.CheckNeedConfigFetch()
		}
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlInfo, "Loaded %d proxies", len(cluster.Proxies))

	return nil
}

// injectTrafficMarker writes the pseudo-GTID / traffic marker in the
// configured format. DEFAULT dml: a single-row REPLACE — a ROW event that
// flashback CAN reverse, so repman's own traffic can never be the reason a
// diverged master is unrecoverable (the pre-2026-07 default, a CREATE OR
// REPLACE VIEW, is DDL and poisoned every flashback). ddl is kept for tests
// exercising the reseed path and for non-GTID positional rejoin, whose
// binlog search greps the UUID as plain text (a row image is not greppable).
// injectTrafficUsesDDL reports whether the pseudo-GTID / traffic marker must
// be the greppable DDL view rather than the flashback-able DML row. Forced by
// OLD-STYLE POSITIONAL replication (force-slave-no-gtid-mode): its rejoin
// greps the binlog for the UUID as plain text (GetBinlogEventPseudoGTID) and a
// row image is not greppable — so DML would break positional rejoin. Also
// honoured when inject-traffic-mode=ddl is set explicitly (tests). GTID
// clusters get the DML row, so repman's own traffic can never poison a
// flashback recovery. This keeps the marker in sync with the replication
// style instead of a blanket default that could break battle-tested topologies.
// Galera (wsrep) always gets the DML row: it has no positional rejoin to grep
// for, and a view replaced on every tick is a cluster-wide DDL (TOI) that
// blocks every node each time (#2195).
func (cluster *Cluster) injectTrafficUsesDDL() bool {
	if cluster.injectTrafficOnWsrep() {
		return false
	}
	return cluster.Conf.ForceSlaveNoGtid || cluster.Conf.InjectTrafficMode == "ddl"
}

// injectTrafficOnWsrep reports a Galera cluster, configured or discovered: every DDL there
// is a cluster-wide TOI, so the marker sends none after its table exists (#2195).
func (cluster *Cluster) injectTrafficOnWsrep() bool {
	return cluster.Conf.MultiMasterWsrep || cluster.GetTopology() == config.TopoMultiMasterWsrep
}

func (cluster *Cluster) injectTrafficMarker(db *sqlx.DB, definer string, readyKey string) error {
	uuid := misc.GetUUID()
	if cluster.isPostgresMaster() {
		return cluster.postgresInjectTrafficMarker(db, uuid, readyKey)
	}
	if cluster.injectTrafficUsesDDL() {
		_, err := db.Exec("CREATE OR REPLACE " + definer + " VIEW replication_manager_schema.pseudo_gtid_v as select '" + uuid + "' from dual")
		return err
	}
	// dml: a single-row REPLACE — a ROW event flashback can reverse. The table
	// and seed row are created ONCE, via THIS proxy connection (the same path
	// the REPLACE takes), so the CREATE lands on the master, is binlogged, and
	// flows to every slave in the SAME binlog stream BEFORE any REPLACE that
	// follows it. Binlog ordering guarantees a slave applies the CREATE before
	// the REPLACE (no 1032), and a reseeded node gets the table in its
	// snapshot. IF NOT EXISTS makes the setup idempotent: it runs again at
	// every traffic start (stopInjectProxiesTraffic) and when the REPLACE finds
	// the table gone (#2195).
	if cluster.injectTrafficTableReady == nil {
		cluster.injectTrafficTableReady = make(map[string]bool)
	}
	if !cluster.injectTrafficTableReady[readyKey] {
		db.Exec("CREATE DATABASE IF NOT EXISTS replication_manager_schema")
		// Only latch on a CONFIRMED CREATE TABLE. If it fails (a restricted
		// write-heartbeat credential without CREATE, a read-only master
		// mid-switchover, a timeout), do NOT set the guard and do NOT fall
		// through to the REPLACE — that would write to a table that may not
		// exist and reintroduce the 1032 this fix removes. Return the error so
		// the next tick retries. Keyed per proxy target so a staging target
		// cannot flip the guard for the main production master.
		if _, err := db.Exec("CREATE TABLE IF NOT EXISTS replication_manager_schema.pseudo_gtid_hist (id INT PRIMARY KEY, uuid VARCHAR(64), ts TIMESTAMP)"); err != nil {
			return err
		}
		if _, err := db.Exec("INSERT IGNORE INTO replication_manager_schema.pseudo_gtid_hist (id, uuid, ts) VALUES (1, '" + uuid + "', NOW())"); err != nil {
			return err
		}
		// The view serves the positional failover only (GetLastPseudoGTID), which Galera
		// never runs: no view there, so a setup rerun adds no TOI beyond IF NOT EXISTS.
		if !cluster.injectTrafficOnWsrep() {
			db.Exec("CREATE OR REPLACE " + definer + " VIEW replication_manager_schema.pseudo_gtid_v AS SELECT uuid FROM replication_manager_schema.pseudo_gtid_hist WHERE id=1")
		}
		cluster.injectTrafficTableReady[readyKey] = true
		// The seed INSERT above already advanced the marker this tick — skip
		// the otherwise-redundant REPLACE with the same uuid.
		return nil
	}
	_, err := db.Exec("REPLACE INTO replication_manager_schema.pseudo_gtid_hist (id, uuid, ts) VALUES (1, '" + uuid + "', NOW())")
	if markerTableMissing(err) {
		// The schema was dropped under a running repman: the next injection creates it
		// again instead of failing until a restart (#2195). This tick still returns the
		// 1146, so ERR00050 shows for one tick before the table is back.
		delete(cluster.injectTrafficTableReady, readyKey)
	}
	return err
}

func (cluster *Cluster) InjectProxiesTraffic() {
	var definer string
	// AUTHORITY GATE: only the Active repman may inject the heartbeat/traffic
	// write (a CREATE OR REPLACE VIEW — a DDL). A standby or a minority that
	// yielded must stay silent in the databases: (1) its SUPER connection
	// bypasses read_only, so these writes were the self-inflicted divergent
	// tail on the old master during splits (GTID out-of-order at rejoin, and
	// DDL — the one thing flashback can never reverse); (2) the write doubles
	// as the peer LIVENESS signal (isPeerAliveViaDatabase): it must only ever
	// advance under the pen of the instance that holds authority.
	if cluster.Conf.Arbitration && !cluster.IsActive() {
		cluster.recordInjectTrafficResult(nil)
		return
	}
	// The injection is not reentrant, so only this goroutine touches the "table ready"
	// flags: a stop seen by the tick is applied here, before the next marker (#2195).
	if cluster.injectTrafficStopped.Swap(false) {
		cluster.injectTrafficTableReady = nil
	}
	// The last error of this run, re-asserted as ERR00050 by the tick (startInjectProxiesTraffic).
	var failed error
	defer func() { cluster.recordInjectTrafficResult(failed) }()
	// Found server from ServerId
	if cluster.Conf.TopologyStaging && cluster.Conf.TestInjectTrafficStaging {
		for _, pr := range cluster.Proxies {
			if pr.GetType() == config.ConstProxySphinx || pr.GetType() == config.ConstProxyMyProxy || !pr.IsInStaging() { // Traffic for staging only
				// Does not yet understand CREATE OR REPLACE VIEW
				continue
			}
			db, err := pr.GetClusterConnection()
			if err != nil {
				failed = err
			} else {
				if pr.GetType() == config.ConstProxyMyProxy {
					definer = "DEFINER = root@localhost"
				} else {
					definer = ""
				}
				if err := cluster.injectTrafficMarker(db, definer, pr.GetId()); err != nil {
					failed = err
				}
				db.Close()
			}
		}
	}

	if cluster.GetMaster() != nil && (cluster.Conf.TestInjectTraffic || cluster.Conf.AutorejoinSlavePositionalHeartbeat || cluster.Conf.MonitorWriteHeartbeat) {
		for _, pr := range cluster.Proxies {
			if pr.GetType() == config.ConstProxySphinx || pr.GetType() == config.ConstProxyMyProxy || (cluster.Conf.TopologyStaging && pr.IsInStaging()) { // skip staging proxy
				// Does not yet understand CREATE OR REPLACE VIEW
				continue
			}
			db, err := pr.GetClusterConnection()
			if err != nil {
				failed = err
			} else {
				if pr.GetType() == config.ConstProxyMyProxy {
					definer = "DEFINER = root@localhost"
				} else {
					definer = ""
				}
				if err := cluster.injectTrafficMarker(db, definer, pr.GetId()); err != nil {
					failed = err
				}
				db.Close()
			}
		}
	}
}

func (cluster *Cluster) IsProxyEqualMaster() bool {
	// Found server from ServerId
	if cluster.GetMaster() != nil {
		for _, pr := range cluster.Proxies {
			db, err := pr.GetClusterConnection()
			if err != nil {
				// if cluster.IsVerbose() {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlErr, "Can't get a proxy connection: %s", err)
				// }
				return false
			}
			defer db.Close()
			if cluster.isPostgresMaster() {
				ok, err := cluster.postgresProxyServesMaster(db)
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlErr, "Can't check the master through the proxy: %s", err)
					return false
				}
				if ok {
					return true
				}
				continue
			}
			var sv map[string]string
			sv, _, err = dbhelper.GetVariables(db, cluster.GetMaster().DBVersion)
			if err != nil {
				// if cluster.IsVerbose() {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlErr, "Can't get variables: %s", err)
				// }
				return false
			}
			var sid uint64
			sid, err = strconv.ParseUint(sv["SERVER_ID"], 10, 64)
			if err != nil {
				// if cluster.IsVerbose() {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlErr, "Can't form proxy server_id convert: %s", err)
				// }
				return false
			}
			// if cluster.IsVerbose() {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlInfo, "Proxy compare master: %d %d", cluster.GetMaster().ServerID, uint(sid))
			// }
			if cluster.GetMaster() != nil && cluster.GetMaster().ServerID == uint64(sid) || pr.GetType() == config.ConstProxySpider {
				return true
			}
		}
	}
	return false
}

func (cluster *Cluster) SetProxyServerMaintenance(serverid uint64) {
	// Found server from ServerId
	server := cluster.GetServerFromId(serverid)
	for _, pr := range cluster.Proxies {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlInfo, "Notify server %s in maintenance in Proxy Type: %s Host: %s Port: %s", server.URL, pr.GetType(), pr.GetHost(), pr.GetPort())
		pr.SetMaintenance(ProxyServerOf(server))
	}
}

// called  by server monitor if state change
func (cluster *Cluster) backendStateChangeProxies() {
	for _, pr := range cluster.Proxies {
		//	pr.SetLock()
		pr.BackendsStateChange()
		//	pr.DelLock()
	}
}

// proxyChecker is a proxy's subscription to the cluster monitor (monitor_subscription.go): its
// check is the proxy's Refresh, each proxy in its own goroutine with its deadline (they were
// refreshed one after the other, one slow proxy holding back the others and the tick).
type proxyChecker struct {
	cluster *Cluster
	proxy   DatabaseProxy
	// applyMu serializes the application of an observation (the Refresh's result, or CheckLate's
	// failed check) to the proxy's fail count and state.
	applyMu sync.Mutex
}

var _ Checker = (*proxyChecker)(nil)

func (pc *proxyChecker) GetId() string { return pc.proxy.GetId() }

// Check refreshes the proxy and applies the result.
func (pc *proxyChecker) Check(wg *sync.WaitGroup) {
	if wg != nil {
		defer wg.Done()
	}
	err := pc.proxy.Refresh()
	pc.applyMu.Lock()
	pc.cluster.applyProxyRefresh(pc.proxy, err)
	pc.applyMu.Unlock()
	if pc.cluster.CanSendGraphiteMetrics() {
		pc.proxy.FetchStats()
	}
}

// CheckLate: the proxy's Refresh is still running after its deadline: a failed check.
func (pc *proxyChecker) CheckLate(running time.Duration) {
	// never wait here (called from the tick): a check applying its result holds the lock, maybe
	// across the change-state script; its result stands for this tick
	if !pc.applyMu.TryLock() {
		return
	}
	defer pc.applyMu.Unlock()
	pc.cluster.applyProxyRefresh(pc.proxy, fmt.Errorf("refresh still running after %s", running.Round(time.Second)))
}

// proxyCheckerOf: the one checker of a proxy, kept across ticks (its applyMu must be the same
// for the check in flight and CheckLate).
func (cluster *Cluster) proxyCheckerOf(pr DatabaseProxy) *proxyChecker {
	cluster.proxyCheckersMu.Lock()
	defer cluster.proxyCheckersMu.Unlock()
	if cluster.proxyCheckers == nil {
		cluster.proxyCheckers = make(map[string]*proxyChecker)
	}
	pc, ok := cluster.proxyCheckers[pr.GetId()]
	if !ok || pc.proxy != pr {
		pc = &proxyChecker{cluster: cluster, proxy: pr}
		cluster.proxyCheckers[pr.GetId()] = pc
	}
	return pc
}

func (cluster *Cluster) dropProxyChecker(id string) {
	cluster.proxyCheckersMu.Lock()
	delete(cluster.proxyCheckers, id)
	cluster.proxyCheckersMu.Unlock()
}

// applyProxyRefresh applies one observation of a proxy: running, or one more failure, Suspect
// then Failed at MaxFail; a state change runs the proxy change-state script.
func (cluster *Cluster) applyProxyRefresh(pr DatabaseProxy, err error) {
	if err == nil {
		pr.SetFailCount(0)
		pr.SetState(stateProxyRunning)
		if pr.HasWaitStartCookie() {
			pr.DelWaitStartCookie()
		}
	} else {
		pr.SetFailCount(pr.GetFailCount() + 1)
		if pr.GetFailCount() >= cluster.Conf.MaxFail {
			if pr.GetFailCount() == cluster.Conf.MaxFail {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, "INFO", "Declaring %s proxy as failed %s:%s %s", pr.GetType(), pr.GetHost(), pr.GetPort(), err)
			}
			pr.SetState(stateFailed)
			pr.DelWaitStopCookie()
			pr.DelRestartCookie()
			pr.DelUnprovisionCookie()
		} else {
			pr.SetState(stateSuspect)
		}
	}
	if pr.GetPrevState() != pr.GetState() {
		cluster.BashScriptPrxServersChangeState(pr, pr.GetState(), pr.GetPrevState())
		pr.SetPrevState(pr.GetState())
	}
}

// refreshProxies starts the proxies' checks, in parallel, and waits for each at most its
// deadline (monitor_subscription.go).
func (cluster *Cluster) refreshProxies(wcg *sync.WaitGroup) {
	defer wcg.Done()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlDbg, "Refresh proxy start")
	subs := cluster.subscriptionsSnapshot(subscriptionHasPrefix(subscriptionProxyPrefix))
	waitSubscriptionRuns(cluster.startDueSubscriptions(subs, time.Now(), nil))
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlDbg, "Refresh proxy end")
}

func (cluster *Cluster) failoverProxies() {
	for _, pr := range cluster.Proxies {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlInfo, "Failover Proxy Type: %s Host: %s Port: %s", pr.GetType(), pr.GetHost(), pr.GetPort())
		pr.Failover()
	}

}

// initProxySQL runs the bootstrap (Init) of the cluster's ProxySQL proxies once the cluster has become Active
// (#2544). initProxies runs every proxy's Init once, at the first monitoring pass, and the ProxySQL one writes
// nothing on a standby: with arbitration an instance starts standby, so it bootstraps ProxySQL when the
// arbitration's decision makes it Active, and again at every later promotion; the standby never does. Without
// arbitration the instance is Active from the start and bootstraps at the first pass. The other proxies are
// not initialised again.
func (cluster *Cluster) initProxySQL() {
	for _, pri := range cluster.GetProxies() {
		if b, ok := pri.(ActiveBootstrapper); ok {
			b.InitOnActivation()
		}
	}
}

func (cluster *Cluster) initProxies() {
	cluster.Lock()
	defer cluster.Unlock()
	for _, pr := range cluster.Proxies {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlInfo, "New proxy monitored: %s %s:%s", pr.GetType(), pr.GetHost(), pr.GetPort())
		pr.Init()
	}
}
