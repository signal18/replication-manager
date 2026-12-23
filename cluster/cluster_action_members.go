// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
)

// The deployment primitives of the three member kinds. Each wraps the cluster's existing
// service calls (prov.go and the orchestrator interface behind it) with no change of
// behaviour: the cookies, the start/stop scripts, the freeze and the waits stay where they
// were. A primitive an orchestrator lacks answers ErrOrchestratorNotSupported.

const (
	actionKindServer = "server"
	actionKindProxy  = "proxy"
	actionKindApp    = "app"
)

// ---------------------------------------------------------------------------------------
// Servers
// ---------------------------------------------------------------------------------------

// serverActionMember is a database server.
type serverActionMember struct {
	c           *Cluster
	s           *ServerMonitor
	id          string // the server's Id: the object is read again after a switchover, as today
	wasMaster   bool   // the master when the action started: a reprovisioned old master is waited started, not rejoined
	inPlace     bool   // the only server, restarted where it is: started and waited up, no rejoin
	reprovSince int64  // the reseed wait's origin (reprovision)
}

// ServerActionMember wraps a server for RunAction.
func (cluster *Cluster) ServerActionMember(s *ServerMonitor) ActionMember {
	m := &serverActionMember{c: cluster, s: s, id: s.Id}
	if master := cluster.GetMaster(); master != nil && master.Id == s.Id {
		m.wasMaster = true
	}
	return m
}

func (m *serverActionMember) ActionName() string           { return m.s.URL }
func (m *serverActionMember) ActionKind() string           { return actionKindServer }
func (m *serverActionMember) IsDown() bool                 { return m.s.IsDown() }
func (m *serverActionMember) ScriptArgs() (string, string) { return m.s.Host, m.s.Port }

// OwnerCluster: the cluster the server belongs to (a child's server monitored by its parent
// has the child's name).
func (m *serverActionMember) OwnerCluster() string {
	if m.s.SourceClusterName != "" {
		return m.s.SourceClusterName
	}
	return m.c.Name
}

// ServiceKey: the orchestrator service the primitives act on.
func (m *serverActionMember) ServiceKey() string { return m.s.ServiceName }

func (m *serverActionMember) onPremiseUpgrade(a DeployAction) bool {
	return a.Kind == ActionUpgrade && m.c.Orchestrator().Traits().UpgradesByScript
}

// ActsBeforeStop: the image pin of an upgrade is pushed before the stop everywhere but on
// Kubernetes, where a patch of a live Deployment would race the controller (cluster_roll.go,
// rollingUpgradeStopUpdateStart).
func (m *serverActionMember) ActsBeforeStop(a DeployAction) bool {
	return a.Kind == ActionUpgrade && !m.onPremiseUpgrade(a) && !m.c.Orchestrator().Traits().DefinitionReplaces
}

func (m *serverActionMember) warnf(format string, args ...interface{}) {
	m.c.LogModulePrintf(m.c.Conf.Verbose, config.ConstLogModMaintenance, config.LvlWarn, format, args...)
}

func (m *serverActionMember) freeze(a DeployAction) {
	if err := m.c.FreezeDatabaseService(m.s); err != nil {
		m.warnf("Action %s: freeze failed on %s: %s (going on unfrozen)", a, m.s.URL, err)
	}
}

func (m *serverActionMember) unfreeze(a DeployAction) {
	if err := m.c.UnfreezeDatabaseService(m.s); err != nil {
		m.warnf("Action %s: unfreeze failed on %s: %s", a, m.s.URL, err)
	}
}

// Stop: frozen (an orchestrated service must not be restarted by the orchestrator the second
// it stops), stopped, then waited until the monitor sees it Failed. A reprovision only checks
// here that it can provision again before it destroys anything: its unprovision is the stop.
func (m *serverActionMember) Stop(a DeployAction) error {
	switch {
	case a.Kind == ActionReprovision:
		m.reprovSince = time.Now().UnixNano()
		return m.c.checkCanReprovision(m.s)
	case m.onPremiseUpgrade(a):
		if err := m.c.StopDatabaseServiceClean(m.s); err != nil {
			return err
		}
		return m.c.WaitDatabaseFailed(m.s)
	}
	m.freeze(a)
	stop := m.c.StopDatabaseService
	if a.Kind == ActionUpgrade && a.Pass == "pull" {
		stop = m.c.StopDatabaseServiceClean // innodb_fast_shutdown=0 before a new release
	}
	if err := m.stopWhenIdle(stop); err != nil {
		return err
	}
	return m.c.WaitDatabaseFailed(m.s)
}

// stopWhenIdle retries a stop the orchestrator refuses because an orchestration of the service
// is still running (OpenSVC 409 "already in progress"), as openSVCRestartWhenIdleV3 does for a
// restart, bounded by orchestrationSettleTimeout. dev3 2026-12-02: the PostgreSQL switchover
// restarts the old primary as a standby; the rolling restart's stop of that server came while
// the switchover's start orchestration was still running and was refused.
func (m *serverActionMember) stopWhenIdle(stop func(*ServerMonitor) error) error {
	deadline := time.Now().Add(orchestrationSettleTimeout)
	for {
		err := stop(m.s)
		if err == nil || !isOrchestrationInProgress(err) || time.Now().After(deadline) {
			return err
		}
		m.warnf("Stop of %s refused while an orchestration runs, retrying: %s", m.s.URL, err)
		time.Sleep(2 * time.Second)
	}
}

// Act: the action on the stopped server.
func (m *serverActionMember) Act(a DeployAction) error {
	switch {
	case a.Kind == ActionReprovision:
		if err := m.c.UnprovisionDatabaseService(m.s); err != nil {
			return err
		}
		if err := m.c.WaitDatabaseFailed(m.s); err != nil {
			return err
		}
		return m.c.InitDatabaseService(m.s)
	case m.onPremiseUpgrade(a):
		// the host step (prov-db-rolling-upgrade-host), then the upgrade script, which starts it
		if err := m.c.rollingUpgradeHostStep(m.s); err != nil {
			return err
		}
		return m.c.UpgradeDatabaseService(m.s)
	case a.Kind == ActionUpgrade:
		return m.c.rollingUpgradeUpdateConfig(m.s, a.Pass == "pull", a.Pass)
	}
	// restart, apply-config: the current definition (plan cap, run args, env), the image kept;
	// non-fatal as it always was: a failed push leaves the previous definition
	if err := m.c.UpgradeDatabaseDeploymentOnStart(m.s, true); err != nil {
		m.warnf("Action %s: deployment refresh failed on %s (continuing on the current one): %s", a, m.s.URL, err)
	}
	return nil
}

// Start: started and waited back in the topology (the rejoin of a replica), or up for a
// server restarted in place and a reprovisioned old master; a reprovision also waits for the
// reseed it armed (#1866).
func (m *serverActionMember) Start(a DeployAction) error {
	switch {
	case a.Kind == ActionReprovision:
		var err error
		if m.wasMaster {
			err = m.c.WaitDatabaseStart(m.s)
		} else {
			err = m.c.StartDatabaseWaitRejoin(m.s)
		}
		if err != nil {
			return err
		}
		return m.c.waitRollingReseed(m.s, m.reprovSince)
	case m.onPremiseUpgrade(a):
		return m.c.WaitDatabaseStart(m.s) // the upgrade script started it
	}
	defer m.unfreeze(a)
	if m.inPlace {
		if err := m.c.StartDatabaseService(m.s); err != nil {
			return err
		}
		return m.c.WaitDatabaseStart(m.s)
	}
	return m.c.StartDatabaseWaitRejoin(m.s)
}

// Restore after a failed step. Nothing is ever undone half-way: a stop that failed leaves the
// server running; an action that failed on a stopped server starts it again on the definition
// it had; a reprovision that failed after its check cannot give the data back: the server is
// left as it is and ERR00143 says so.
func (m *serverActionMember) Restore(a DeployAction, failedStep string) string {
	if a.Kind == ActionReprovision {
		switch failedStep {
		case ActionStepStop:
			return "untouched (the check before the reprovision failed, nothing was destroyed)"
		case ActionStepAct:
			return "destroyed and not provisioned again: provision it once the cause is fixed"
		}
		return "provisioned again but not back in the topology (or its reseed failed)"
	}
	if m.onPremiseUpgrade(a) {
		if failedStep == ActionStepStop {
			return "as it was (its stop failed)"
		}
		if failedStep == ActionStepAct {
			if err := m.c.StartDatabaseService(m.s); err != nil {
				return "stopped: its upgrade failed and its start too: " + err.Error()
			}
			return "started again on its previous packages"
		}
		return "stopped (it did not come back)"
	}
	switch failedStep {
	case ActionStepStop:
		m.unfreeze(a)
		return "as it was (its stop failed)"
	case ActionStepAct:
		if m.ActsBeforeStop(a) {
			return "running, untouched (the action failed before its stop)"
		}
		err := m.c.StartDatabaseWaitRejoin(m.s)
		m.unfreeze(a)
		if err != nil {
			return "stopped: the action failed and the start on its previous definition too: " + err.Error()
		}
		return "started again on its previous definition"
	}
	return "stopped (its start failed)"
}

// rollingUpgradeUpdateConfig pushes the image and its pull policy of an upgrade pass, with the
// fatality rules of rollingUpgradeStopUpdateStart (cluster_roll.go): on Kubernetes the "pull"
// pass's patch is the upgrade itself (fatal), the "clean" pass's a cleanup (warned); elsewhere
// it stays best effort.
func (cluster *Cluster) rollingUpgradeUpdateConfig(server *ServerMonitor, forcePull bool, phase string) error {
	isKubernetes := cluster.Orchestrator().Traits().DefinitionReplaces
	cfgErr := cluster.UpdateDatabaseServiceConfig(server, forcePull)
	if cfgErr == nil {
		return nil
	}
	if isKubernetes && forcePull {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Rolling upgrade (%s): failed to update service config for %s: %s", phase, server.URL, cfgErr)
		return cfgErr
	}
	if isKubernetes {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Rolling upgrade (%s): cleanup incomplete on %s, Deployment still forced to PullAlways: %s", phase, server.URL, cfgErr)
		return nil
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Rolling upgrade (%s): failed to update service config for %s: %s", phase, server.URL, cfgErr)
	return nil
}

// checkCanReprovision is what a reprovision checks before it destroys a server: the
// orchestrator answers and, on OpenSVC, the service definition renders. A failure here leaves
// the server untouched.
func (cluster *Cluster) checkCanReprovision(server *ServerMonitor) error {
	if err := cluster.Orchestrator().Check(); err != nil {
		return fmt.Errorf("the orchestrator does not answer: %w", err)
	}
	if _, _, err := cluster.Orchestrator().Definition(cluster.describeServiceIdentity(server)); err != nil && !errors.Is(err, ErrOrchestratorNotSupported) {
		return fmt.Errorf("the service definition does not render: %w", err)
	}
	return nil
}

// clusterRollingHost is the cluster side of the rolling workflow.
type clusterRollingHost struct{ c *Cluster }

func serverOf(m ActionMember) *serverActionMember {
	sm, _ := m.(*serverActionMember)
	return sm
}

// replicas: the members that are replicas, in the cluster's replica order (cluster.slaves),
// ignored servers left out, as the rolling loops did.
func (h clusterRollingHost) replicas(members []ActionMember) []ActionMember {
	byID := map[string]ActionMember{}
	for _, m := range members {
		if sm := serverOf(m); sm != nil {
			byID[sm.id] = m
		}
	}
	var out []ActionMember
	for _, s := range h.c.slaves {
		if s == nil || s.IsIgnored() {
			continue
		}
		if m, ok := byID[s.Id]; ok {
			out = append(out, m)
		}
	}
	return out
}

func (h clusterRollingHost) master(members []ActionMember) ActionMember {
	master := h.c.GetMaster()
	if master == nil {
		return nil
	}
	for _, m := range members {
		if sm := serverOf(m); sm != nil && sm.id == master.Id {
			return m
		}
	}
	return nil
}

func (h clusterRollingHost) prepare(m ActionMember, waitBinlogBackup bool) func() {
	sm := serverOf(m)
	if sm == nil {
		return func() {}
	}
	s := sm.s
	enabled := !s.IsMaintenance
	if enabled {
		s.SwitchMaintenance()
	}
	if waitBinlogBackup {
		logged := false
		for s.IsBackingUpBinaryLog {
			if !logged {
				h.c.LogModulePrintf(h.c.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting %s to finish binlog backup", s.URL)
				logged = true
			}
			time.Sleep(time.Second)
		}
	}
	return func() {
		if enabled {
			s.SwitchMaintenance()
		}
	}
}

func (h clusterRollingHost) syncToMaster(m ActionMember) error {
	sm := serverOf(m)
	if sm == nil {
		return nil
	}
	master := h.c.GetMaster()
	if master == nil {
		return errors.New("no master found for the sync")
	}
	sm.s.WaitSyncToMaster(master)
	return nil
}

// switchoverAway: today's SwitchoverWaitTest, then the old master read again by its Id; moved is
// false when the master stayed the same.
func (h clusterRollingHost) switchoverAway(oldMaster ActionMember) (bool, error) {
	sm := serverOf(oldMaster)
	h.c.SwitchoverWaitTest()
	if h.c.GetMaster() == nil {
		return false, errors.New("no master found after the switchover")
	}
	s := h.c.GetServerFromName(sm.id)
	if s == nil || h.c.GetMaster().DSN == s.DSN {
		return false, nil
	}
	sm.s = s
	// The old master is acted on once it is back as a replica (the monitor's state): a
	// PostgreSQL switchover restarts the old primary as a standby, and its stop must not
	// race that start (dev3 2026-12-02: OpenSVC refused it, 409 then 408 "is starting").
	// A MariaDB old master is a replica as soon as the switchover ends: no wait.
	if err := h.c.WaitDatabaseReplica(s); err != nil {
		return true, fmt.Errorf("the old master %s is not back as a replica after the switchover: %w", s.URL, err)
	}
	return true, nil
}

func (h clusterRollingHost) switchoverBack() { h.c.SwitchOver() }

func (h clusterRollingHost) isCurrentMaster(m ActionMember) bool {
	sm := serverOf(m)
	master := h.c.GetMaster()
	return sm != nil && master != nil && master.Id == sm.id
}

// ---------------------------------------------------------------------------------------
// Proxies
// ---------------------------------------------------------------------------------------

// proxyActionMember is a proxy service.
type proxyActionMember struct {
	c *Cluster
	p DatabaseProxy
}

// ProxyActionMember wraps a proxy for RunAction.
func (cluster *Cluster) ProxyActionMember(p DatabaseProxy) ActionMember {
	return &proxyActionMember{c: cluster, p: p}
}

func (m *proxyActionMember) ActionName() string           { return m.p.GetName() }
func (m *proxyActionMember) ActionKind() string           { return actionKindProxy }
func (m *proxyActionMember) IsDown() bool                 { return m.p.IsDown() }
func (m *proxyActionMember) ScriptArgs() (string, string) { return m.p.GetHost(), m.p.GetPort() }

func (m *proxyActionMember) Stop(a DeployAction) error {
	if err := m.c.StopProxyService(m.p); err != nil {
		return err
	}
	return m.c.waitMemberState(m.ActionName(), "down", m.c.memberWait(nil), m.p.IsDown, func() { m.c.MarkDue(ProxyMember(m.p)) })
}

// Act: the current definition pushed while the proxy is stopped; an orchestrator without the
// concept skips it (the start re-fetches the configuration where it can).
func (m *proxyActionMember) Act(a DeployAction) error {
	err := m.c.Orchestrator().Refresh(m.c.describeProxyIdentity(m.p), Refresh{})
	if errors.Is(err, ErrOrchestratorNotSupported) {
		m.c.LogModulePrintf(m.c.Conf.Verbose, config.ConstLogModMaintenance, config.LvlInfo, "Action %s on %s: no definition refresh on this orchestrator", a, m.p.GetName())
		return nil
	}
	return err
}

func (m *proxyActionMember) Start(a DeployAction) error {
	if err := m.c.StartProxyService(m.p); err != nil {
		return err
	}
	return m.c.waitMemberState(m.ActionName(), "up", m.c.memberWait(nil), func() bool { return !m.p.IsDown() }, func() { m.c.MarkDue(ProxyMember(m.p)) })
}

func (m *proxyActionMember) Restore(a DeployAction, failedStep string) string {
	switch failedStep {
	case ActionStepStop:
		return "as it was (its stop failed)"
	case ActionStepAct:
		if err := m.c.StartProxyService(m.p); err != nil {
			return "stopped: the action failed and its start too: " + err.Error()
		}
		return "started again on its previous definition"
	}
	return "stopped or not back (its start failed)"
}

// ---------------------------------------------------------------------------------------
// Apps
// ---------------------------------------------------------------------------------------

// appActionMember is an app service, or one instance of it on a node.
type appActionMember struct {
	c    *Cluster
	app  *App
	node string // "" = the service (all its instances, or the default agent on OpenSVC v2)
}

// AppActionMembers are the members of an app for an action: the instance on node when one is
// given; one member per running instance of an app that runs several (OpenSVC v3), so a flex
// app keeps instances up while another restarts; else the service as a whole.
func (cluster *Cluster) AppActionMembers(app *App, node string) []ActionMember {
	if !AppRestartAllNodes(node) {
		return []ActionMember{&appActionMember{c: cluster, app: app, node: node}}
	}
	if nodes, err := cluster.Orchestrator().InstanceNodes(cluster.describeAppIdentity(app)); err == nil && len(nodes) > 1 {
		out := make([]ActionMember, 0, len(nodes))
		for _, n := range nodes {
			out = append(out, &appActionMember{c: cluster, app: app, node: n})
		}
		return out
	}
	return []ActionMember{&appActionMember{c: cluster, app: app}}
}

func (m *appActionMember) ActionName() string {
	if m.node != "" {
		return m.app.Name + "@" + m.node
	}
	return m.app.Name
}
func (m *appActionMember) ActionKind() string           { return actionKindApp }
func (m *appActionMember) ScriptArgs() (string, string) { return m.app.Host, m.app.Port }

// IsDown: the app's monitor state, or its server's when the app is checked through it (an
// engine app in rdbms mode).
func (m *appActionMember) IsDown() bool {
	if s := m.c.appMonitorServer(m.app); s != nil {
		return s.IsDown()
	}
	return m.app.IsDown()
}

// markDue asks for a check of the member at the next tick: the app's own, or its server's.
func (m *appActionMember) markDue() {
	if s := m.c.appMonitorServer(m.app); s != nil {
		m.c.MarkDue(ServerMember(s))
		return
	}
	m.c.MarkDue(AppMember(m.app))
}

// instanceUp reads the orchestrator's instance state of one node (OpenSVC v3): an instance
// stop or start is not seen by the app's check while other instances answer.
func (m *appActionMember) instanceUp() bool {
	nodes, err := m.c.Orchestrator().InstanceNodes(m.c.describeAppIdentity(m.app))
	if err != nil {
		return false
	}
	for _, n := range nodes {
		if strings.EqualFold(n, m.node) {
			return true
		}
	}
	return false
}

func (m *appActionMember) instanceLevel() bool {
	if m.node == "" {
		return false
	}
	_, err := m.c.Orchestrator().InstanceNodes(m.c.describeAppIdentity(m.app))
	return !errors.Is(err, ErrOrchestratorNotSupported)
}

func (m *appActionMember) Stop(a DeployAction) error {
	if err := m.c.Orchestrator().Stop(m.c.describeAppIdentity(m.app), m.node); err != nil {
		return err
	}
	return m.waitStopped()
}

// waitStopped waits until the orchestrator observes the app (or its instance on the node)
// stopped: no instance running and none still in its stop. The app's own check is not the
// signal: its port refuses or its name stops resolving at the first second of the stop, while
// the orchestrator stops the rest of the service (volumes, sidecars, a slow container exit);
// a start sent then is refused, 408 "<svc> is stopping on <node>" (Elasticsearch and Manticore
// on dev3, the CDC apps on RapidSpace: the restart and the apply-config ended at their start
// step and the app was started by hand). Only an orchestrator that does not tell
// (ErrOrchestratorNotSupported) leaves the decision to the app's monitor state. The wait is
// bounded by memberWait; past it the step fails with what the orchestrator still shows, and the
// action's failure state (ERR00143) names the member and the stop step.
func (m *appActionMember) waitStopped() error {
	orch := m.c.Orchestrator()
	if _, _, err := m.c.appServiceStopped(orch, m.app, m.node); errors.Is(err, ErrOrchestratorNotSupported) {
		return m.c.waitMemberState(m.ActionName(), "down", m.c.memberWait(m.app), m.IsDown, m.markDue)
	}
	detail := ""
	stopped := func() bool {
		ok, d, err := m.c.appServiceStopped(orch, m.app, m.node)
		if err != nil {
			detail = "orchestrator state not read: " + err.Error()
			return false
		}
		detail = d
		return ok
	}
	if err := m.c.waitMemberState(m.ActionName(), "stopped by the orchestrator", m.c.memberWait(m.app), stopped, m.markDue); err != nil {
		return fmt.Errorf("%w (%s)", err, detail)
	}
	return nil
}

// Act: apply-config pushes the definition and the config and secret maps (#2488's apply);
// a restart refreshes the definition first, as the OpenSVC v3 restart did, non-fatal.
func (m *appActionMember) Act(a DeployAction) error {
	orch := m.c.Orchestrator()
	if a.Kind == ActionApplyConfig {
		if err := orch.Refresh(m.c.describeAppIdentity(m.app), Refresh{}); err != nil {
			return fmt.Errorf("refresh of the service definition: %w", err)
		}
		if err := orch.Refresh(m.c.describeAppIdentity(m.app), Refresh{Scope: refreshConfig}); err != nil {
			return fmt.Errorf("refresh of the config and secret maps: %w", err)
		}
		return nil
	}
	if err := orch.Refresh(m.c.describeAppIdentity(m.app), Refresh{}); err != nil && !errors.Is(err, ErrOrchestratorNotSupported) {
		m.c.LogModulePrintf(m.c.Conf.Verbose, config.ConstLogModMaintenance, config.LvlWarn, "Action %s: app %s starts on its current definition, the refresh failed: %s", a, m.app.Name, err)
	}
	// the variable maps the orchestrator holds against what repman renders now (a plan change, the
	// configurator's script): pushed first when they differ, so the instance starts on the plan its
	// definition now caps. Read from the orchestrator, so a change made before a repman restart is
	// seen too. A restart refreshed the definition only: an Elasticsearch app at 64 GB kept its 8 GB
	// heap (test host, 09/12).
	current, err := orch.ConfigCurrent(m.c.describeAppIdentity(m.app))
	if err != nil && !errors.Is(err, ErrOrchestratorNotSupported) {
		m.c.LogModulePrintf(m.c.Conf.Verbose, config.ConstLogModMaintenance, config.LvlWarn, "Action %s: app %s: its variable maps not read (%s): pushed again", a, m.app.Name, err)
	}
	if !current && !errors.Is(err, ErrOrchestratorNotSupported) {
		if perr := orch.Refresh(m.c.describeAppIdentity(m.app), Refresh{Scope: refreshConfig}); perr != nil {
			m.c.LogModulePrintf(m.c.Conf.Verbose, config.ConstLogModMaintenance, config.LvlWarn, "Action %s: app %s starts on its former configuration, the push of its variable maps failed: %s", a, m.app.Name, perr)
		} else {
			m.c.LogModulePrintf(m.c.Conf.Verbose, config.ConstLogModMaintenance, config.LvlInfo, "Action %s: app %s: its variable maps differed from what repman renders, pushed before its start", a, m.app.Name)
		}
	}
	return nil
}

func (m *appActionMember) Start(a DeployAction) error {
	if err := m.c.Orchestrator().Start(m.c.describeAppIdentity(m.app), m.node); err != nil {
		return err
	}
	if m.instanceLevel() {
		return m.c.waitMemberState(m.ActionName(), "instance up", m.c.memberWait(nil), m.instanceUp, nil)
	}
	return m.c.waitMemberState(m.ActionName(), "up", m.c.memberWait(m.app), m.serviceUp, m.markDue)
}

// serviceUp: the orchestrator runs an instance of the app, and the app's monitor state is not
// down. The monitor state alone is the one before the restart until the next check ends: an
// Elasticsearch already in AppWarning (a yellow cluster) passed the wait at once while OpenSVC
// had not started it yet (dev3, 08/12). An orchestrator that does not list its instances
// (ErrOrchestratorNotSupported) leaves the monitor state alone to decide.
func (m *appActionMember) serviceUp() bool {
	nodes, err := m.c.Orchestrator().InstanceNodes(m.c.describeAppIdentity(m.app))
	if err != nil && !errors.Is(err, ErrOrchestratorNotSupported) {
		return false
	}
	if err == nil && len(nodes) == 0 {
		return false
	}
	return !m.IsDown()
}

func (m *appActionMember) Restore(a DeployAction, failedStep string) string {
	switch failedStep {
	case ActionStepStop:
		return "as it was (its stop failed)"
	case ActionStepAct:
		if err := m.c.Orchestrator().Start(m.c.describeAppIdentity(m.app), m.node); err != nil {
			return "stopped: the action failed and its start too: " + err.Error()
		}
		return "started again on its previous definition"
	}
	return "stopped or not back (its start failed)"
}

// ---------------------------------------------------------------------------------------
// Waits: on the member's monitor state, never a ping of our own.
// ---------------------------------------------------------------------------------------

// memberWait bounds a state wait: monitoring-wait-retry ticks, as the database waits, plus the
// app's check interval for an app (its check runs on its interval unless MarkDue made it due).
func (cluster *Cluster) memberWait(app *App) time.Duration {
	d := time.Duration(cluster.Conf.MonitorWaitRetry) * time.Duration(cluster.Conf.MonitoringTicker) * time.Second
	if app != nil {
		d += appCheckInterval(app.AppConfig) * 2
	}
	if d <= 0 {
		d = time.Minute
	}
	return d
}

// actionWaitPoll is how often a wait reads the state (a variable for the tests).
var actionWaitPoll = time.Second

// waitMemberState waits until cond holds, read every actionWaitPoll, for at most d. nudge,
// when set, asks the scheduler for a check of the member at each poll (MarkDue is idempotent):
// the check right after a stop can still pass while the orchestrator stops the service
// asynchronously, and the member must not wait a whole check interval for the next one
// (dev3 2026-12-02: 65 s for valkey1 with one mark only).
func (cluster *Cluster) waitMemberState(member, what string, d time.Duration, cond func() bool, nudge func()) error {
	deadline := time.Now().Add(d)
	for {
		if cond() {
			return nil
		}
		if nudge != nil {
			nudge()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s not %s after %s", member, what, d)
		}
		time.Sleep(actionWaitPoll)
	}
}
