// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/state"
)

// The cluster action workflow (DEPLOY_VS_MONITOR_MODEL.md 4.5, as built): the deployment gives
// three primitives per member (Stop, Act, Start), the cluster chooses the workflow that runs
// them across its members by topology and family:
//   - a replicated database cluster: the rolling workflow, replicas first, a switchover, the
//     old master last, then the switchover back (rollingSwitchoverWorkflow);
//   - anything else (active-passive or single server, apps, proxies): stop, act, start, member
//     after member, each waited back in its monitor state (memberByMemberWorkflow).
// Every step is logged in the maintenance log with what it ran (F11), the Act step is
// replaced by the client's script when one is set (F6: prov-db-action-script,
// prov-proxy-action-script, prov-app-action-script), a running action is CINF0043 and a failed
// step ERR00143, which names the member and the step (T3/T5).

// The action kinds a member can be asked for.
const (
	ActionRestart     = "restart"      // stop, refresh the definition (image kept), start
	ActionApplyConfig = "apply-config" // stop, push the definition and the config maps, start
	ActionUpgrade     = "upgrade"      // stop, pin the release, start (two passes on image orchestrators)
	ActionReprovision = "reprovision"  // destroy and recreate the service (the data goes: the reseed follows)
)

// The steps of a member's run, as logged and as named by ERR00143.
const (
	ActionStepCheck      = "check"
	ActionStepStop       = "stop"
	ActionStepAct        = "act"
	ActionStepScript     = "script"
	ActionStepStart      = "start"
	ActionStepSync       = "sync"
	ActionStepSwitchover = "switchover"
)

// DeployAction is what a member is asked to do. Pass is the upgrade's pass on an image
// orchestrator ("pull", then "clean"), empty otherwise.
type DeployAction struct {
	Kind string
	Pass string
	Args map[string]string
}

func (a DeployAction) String() string {
	if a.Pass != "" {
		return a.Kind + " (" + a.Pass + ")"
	}
	return a.Kind
}

// ActionMember is one deployed instance as the workflow sees it: its facts, read from its
// monitor, and its deployment primitives, which call today's orchestrator code.
type ActionMember interface {
	ActionName() string // server URL, proxy name, app name (app@node for one instance)
	ActionKind() string // "server", "proxy", "app": selects the client script key
	IsDown() bool       // the monitor's view

	// Stop stops the member and waits until its monitor sees it down.
	Stop(a DeployAction) error
	// Act is the action itself, the member stopped (or running, see actsBeforeStop).
	Act(a DeployAction) error
	// Start starts the member and waits until its monitor state is back (a rejoin for a
	// replica, a start for a server restarted in place, the app's or proxy's state).
	Start(a DeployAction) error
	// Restore puts the member back as found after a failed step: running on its old
	// definition when it was stopped by the workflow, never a half-done action. It returns
	// what the member is left as, for ERR00143.
	Restore(a DeployAction, failedStep string) string
	// ScriptArgs are the non-secret arguments of the client's action script (host, port).
	ScriptArgs() (host string, port string)
}

// actsBeforeStop is the optional capability of a member whose action is pushed while it runs
// (OpenSVC's image pin is inert until the next start: pushed before the stop, as today).
type actsBeforeStop interface {
	ActsBeforeStop(a DeployAction) bool
}

// ActionStep is one logged step of an action run.
type ActionStep struct {
	Member string    `json:"member"`
	Step   string    `json:"step"`
	Result string    `json:"result"` // "ok" or the error
	At     time.Time `json:"at"`
}

// actionRunner runs the steps of one action over members. Its functions are fields so the
// workflows are tested without a cluster.
type actionRunner struct {
	action    DeployAction
	logf      func(level string, format string, args ...interface{})
	scriptFor func(kind string) string                                  // the client script of a member kind, "" for none
	runScript func(m ActionMember, a DeployAction, script string) error // the client script's run
	progress  func(member, step string)                                 // CINF0043
	failed    func(member, step string, err error, leftAs string)       // ERR00143
	succeeded func(member string)                                       // clears that member's ERR00143
	refused   func(member, reason string)                               // ERR00144: a member skipped by the guard
}

// step logs and records one step.
func (r *actionRunner) step(member, step string, fn func() error) error {
	if r.progress != nil {
		r.progress(member, step)
	}
	r.logf(config.LvlInfo, "Action %s on %s: %s", r.action, member, step)
	err := fn()
	if err != nil {
		r.logf(config.LvlErr, "Action %s on %s: %s failed: %s", r.action, member, step, err)
	}
	return err
}

// fail records a failed step: the member is restored, the state says where it stopped.
func (r *actionRunner) fail(m ActionMember, a DeployAction, step string, err error) error {
	leftAs := m.Restore(a, step)
	r.logf(config.LvlErr, "Action %s stopped on %s at %s: %s; the member is %s", a, m.ActionName(), step, err, leftAs)
	if r.failed != nil {
		r.failed(m.ActionName(), step, err, leftAs)
	}
	return fmt.Errorf("action %s stopped on %s at %s: %w", a, m.ActionName(), step, err)
}

// act runs the Act step, or the client's script in its place (F6).
func (r *actionRunner) act(m ActionMember, a DeployAction) error {
	if r.scriptFor != nil {
		if script := r.scriptFor(m.ActionKind()); script != "" {
			return r.step(m.ActionName(), ActionStepScript, func() error { return r.runScript(m, a, script) })
		}
	}
	return r.step(m.ActionName(), ActionStepAct, func() error { return m.Act(a) })
}

// member runs stop, act, start on one member. A failed step stops it there and restores the
// member (Restore); the caller stops the workflow.
func (r *actionRunner) member(m ActionMember, a DeployAction) error {
	before := false
	if ab, ok := m.(actsBeforeStop); ok {
		before = ab.ActsBeforeStop(a)
	}
	if before {
		if err := r.act(m, a); err != nil {
			return r.fail(m, a, ActionStepAct, err)
		}
	}
	if err := r.step(m.ActionName(), ActionStepStop, func() error { return m.Stop(a) }); err != nil {
		return r.fail(m, a, ActionStepStop, err)
	}
	if !before {
		if err := r.act(m, a); err != nil {
			return r.fail(m, a, ActionStepAct, err)
		}
	}
	if err := r.step(m.ActionName(), ActionStepStart, func() error { return m.Start(a) }); err != nil {
		return r.fail(m, a, ActionStepStart, err)
	}
	if r.succeeded != nil {
		r.succeeded(m.ActionName())
	}
	return nil
}

// refuse records a member the guard skipped: logged, ERR00144, the workflow goes on.
func (r *actionRunner) refuse(member, reason string) {
	r.logf(config.LvlErr, "Action %s: %s refused and skipped: %s", r.action, member, reason)
	if r.refused != nil {
		r.refused(member, reason)
	}
}

// actionOwned is what the guard asks a member: the cluster that owns it and the orchestrator
// service it acts on ("" when the member has no service name of its own to check).
type actionOwned interface {
	OwnerCluster() string
	ServiceKey() string
}

// guard keeps the members the cluster running the action owns. A member owned by another
// cluster (a child's or a parent's server monitored here) is skipped silently, one debug line:
// the member lists leave those out already (serverActionMembers), it is the topology, not an
// anomaly. It refuses, with ERR00144, and skips the real anomalies: a member whose service is
// another cluster's, and a member whose service another member already acts on. Found on
// dev3: the child cluster's db1, monitored by its parent (AddChildServers), carried the
// parent's service name of the parent's master (dev3/svc/db1).
func (r *actionRunner) guard(owner string, members []ActionMember) []ActionMember {
	kept := make([]ActionMember, 0, len(members))
	services := map[string]string{}
	for _, m := range members {
		if m == nil {
			continue
		}
		o, ok := m.(actionOwned)
		if !ok {
			kept = append(kept, m)
			continue
		}
		if oc := o.OwnerCluster(); oc != "" && oc != owner {
			r.logf(config.LvlDbg, "Action %s: %s left out, it belongs to cluster %s", r.action, m.ActionName(), oc)
			continue
		}
		if svc := o.ServiceKey(); svc != "" {
			if !strings.HasPrefix(svc, owner+"/") {
				r.refuse(m.ActionName(), "its service "+svc+" is not one of cluster "+owner)
				continue
			}
			if other, dup := services[svc]; dup {
				r.refuse(m.ActionName(), "its service "+svc+" is the one of "+other)
				continue
			}
			services[svc] = m.ActionName()
		}
		kept = append(kept, m)
	}
	return kept
}

// actionWorkflow runs an action across members.
type actionWorkflow interface {
	Name() string
	Run(r *actionRunner, members []ActionMember) error
}

// memberByMemberWorkflow: stop, act, start, one member after the other, each waited back in its
// monitor state by its Start. The first failure stops the workflow.
type memberByMemberWorkflow struct{}

func (memberByMemberWorkflow) Name() string { return "member by member" }

func (memberByMemberWorkflow) Run(r *actionRunner, members []ActionMember) error {
	for _, m := range members {
		if m == nil {
			continue
		}
		if err := r.member(m, r.action); err != nil {
			return err
		}
	}
	return nil
}

// rollingPolicy is what differs between today's rolling restart, reprovision and upgrade, kept
// as it was (the gate of this refactor: the same order, the same switchovers).
type rollingPolicy struct {
	passes           []string // the upgrade's "pull" then "clean" on image orchestrators; one empty pass otherwise
	syncDownReplica  bool     // restart: a replica found down is not touched but still awaited in sync
	waitBinlogBackup bool     // restart, on-premise upgrade: wait for a running binlog backup first
	oldMasterDownErr bool     // restart, upgrade: an old master down after the switchover is an error (reprovision: skipped)
}

// rollingHost is what the rolling workflow asks the cluster: the members' roles (the monitors'
// facts) and the topology steps. It makes no service call: those are the members' primitives.
type rollingHost interface {
	replicas(members []ActionMember) []ActionMember // in the cluster's replica order
	master(members []ActionMember) ActionMember     // the master before the action, nil if none
	// prepare puts a member in maintenance (if it is not) and waits for its binlog backup;
	// release undoes the maintenance it set.
	prepare(m ActionMember, waitBinlogBackup bool) (release func())
	// syncToMaster waits until m caught up with the current master; an error when there is none.
	syncToMaster(m ActionMember) error
	// switchoverAway switches the master over to a replica; moved is false when the master
	// stayed the same (no candidate): the old master is then left alone, as today.
	switchoverAway(oldMaster ActionMember) (moved bool, err error)
	// switchoverBack switches over again once the old master is done (today's final SwitchOver).
	switchoverBack()
	// isCurrentMaster: m is the master now (the guard: never act on it as a replica)
	isCurrentMaster(m ActionMember) bool
}

// rollingSwitchoverWorkflow: each replica stopped, acted on, started and awaited in sync; then a
// switchover; then the old master; then the final switchover. Upgrade passes run over all the
// replicas pass after pass, then over the old master pass after pass, as today.
type rollingSwitchoverWorkflow struct {
	host   rollingHost
	policy rollingPolicy
}

func (rollingSwitchoverWorkflow) Name() string { return "rolling with switchover" }

func (w rollingSwitchoverWorkflow) Run(r *actionRunner, members []ActionMember) error {
	passes := w.policy.passes
	if len(passes) == 0 {
		passes = []string{""}
	}
	oldMaster := w.host.master(members)
	if oldMaster == nil {
		return errors.New("no master found for a rolling " + r.action.Kind)
	}
	replicas := w.host.replicas(members)
	for _, pass := range passes {
		a := r.action
		a.Pass = pass
		for _, m := range replicas {
			if w.host.isCurrentMaster(m) {
				r.refuse(m.ActionName(), "it is the current master, the workflow expected a replica")
				continue
			}
			if m.IsDown() {
				if w.policy.syncDownReplica {
					if err := w.host.syncToMaster(m); err != nil {
						return err
					}
				}
				continue
			}
			release := w.host.prepare(m, w.policy.waitBinlogBackup)
			if err := r.member(m, a); err != nil {
				release()
				return err
			}
			if err := r.step(m.ActionName(), ActionStepSync, func() error { return w.host.syncToMaster(m) }); err != nil {
				release()
				return err
			}
			release()
		}
	}
	var moved bool
	if err := r.step(oldMaster.ActionName(), ActionStepSwitchover, func() error {
		var err error
		moved, err = w.host.switchoverAway(oldMaster)
		return err
	}); err != nil {
		return err
	}
	if !moved {
		r.logf(config.LvlInfo, "Action %s: the master %s is the same after the switchover, it is left as it is", r.action, oldMaster.ActionName())
		return nil
	}
	if oldMaster.IsDown() {
		if w.policy.oldMasterDownErr {
			return fmt.Errorf("action %s: the old master %s is down after the switchover", r.action, oldMaster.ActionName())
		}
		return nil
	}
	release := w.host.prepare(oldMaster, w.policy.waitBinlogBackup)
	for _, pass := range passes {
		a := r.action
		a.Pass = pass
		if err := r.member(oldMaster, a); err != nil {
			release()
			return err
		}
		if err := r.step(oldMaster.ActionName(), ActionStepSync, func() error { return w.host.syncToMaster(oldMaster) }); err != nil {
			release()
			return err
		}
	}
	release()
	r.step(oldMaster.ActionName(), ActionStepSwitchover, func() error { w.host.switchoverBack(); return nil })
	return nil
}

// RunAction runs an action over members with the workflow its topology and family select. It
// is the cluster's single entry for lifecycle actions on deployed members.
func (cluster *Cluster) RunAction(a DeployAction, members []ActionMember) error {
	return cluster.runActionWith(cluster.workflowFor(a, members), a, members)
}

// workflowFor selects the workflow: the rolling one for servers of a replicated cluster with a
// replica, member by member otherwise.
func (cluster *Cluster) workflowFor(a DeployAction, members []ActionMember) actionWorkflow {
	if allServers(members) && len(members) > 1 && len(cluster.slaves) > 0 {
		return rollingSwitchoverWorkflow{host: clusterRollingHost{cluster}, policy: rollingPolicyFor(cluster, a)}
	}
	return memberByMemberWorkflow{}
}

func allServers(members []ActionMember) bool {
	for _, m := range members {
		if m == nil || m.ActionKind() != actionKindServer {
			return false
		}
	}
	return len(members) > 0
}

// rollingPolicyFor keeps each rolling action's differences as they were.
func rollingPolicyFor(cluster *Cluster, a DeployAction) rollingPolicy {
	switch a.Kind {
	case ActionRestart, ActionApplyConfig:
		return rollingPolicy{syncDownReplica: true, waitBinlogBackup: true, oldMasterDownErr: true}
	case ActionReprovision:
		return rollingPolicy{}
	case ActionUpgrade:
		if cluster.Orchestrator().Traits().UpgradesByScript {
			return rollingPolicy{waitBinlogBackup: true, oldMasterDownErr: true}
		}
		return rollingPolicy{passes: []string{"pull", "clean"}, oldMasterDownErr: true}
	}
	return rollingPolicy{oldMasterDownErr: true}
}

// runActionWith runs a chosen workflow with the cluster's logging, script and states.
func (cluster *Cluster) runActionWith(w actionWorkflow, a DeployAction, members []ActionMember) error {
	reg := cluster.actionRegistry()
	id := reg.begin(a)
	defer reg.end(id)
	r := &actionRunner{
		action: a,
		logf: func(level string, format string, args ...interface{}) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModMaintenance, level, format, args...)
		},
		scriptFor: cluster.actionScriptFor,
		runScript: cluster.runActionScript,
		progress:  func(member, step string) { reg.progress(id, member, step) },
		failed:    func(member, step string, err error, leftAs string) { reg.fail(a, member, step, err, leftAs) },
		succeeded: reg.clear,
		refused:   func(member, reason string) { reg.refuse(a, member, reason) },
	}
	// the guard judges the members again: what an earlier run refused is that run's, and a
	// member no longer listed (a child's server, now left out) must not keep its ERR00144
	reg.resetRefused()
	members = r.guard(cluster.Name, members)
	names := make([]string, 0, len(members))
	for _, m := range members {
		if m != nil {
			names = append(names, m.ActionName())
		}
	}
	r.logf(config.LvlInfo, "Action %s started, workflow %s, members %s", a, w.Name(), strings.Join(names, ", "))
	err := w.Run(r, members)
	if err != nil {
		r.logf(config.LvlErr, "Action %s ended on an error: %s", a, err)
		return err
	}
	r.logf(config.LvlInfo, "Action %s completed", a)
	return nil
}

// actionScriptFor is the client's script replacing the Act step of a member kind (F6). The
// app's comes from its own config; the cluster key is read here for the database and proxy.
func (cluster *Cluster) actionScriptFor(kind string) string {
	switch kind {
	case actionKindServer:
		return cluster.Conf.ProvDbActionScript
	case actionKindProxy:
		return cluster.Conf.ProvProxyActionScript
	case actionKindApp:
		return cluster.Conf.ProvAppActionScript
	}
	return ""
}

// runActionScript runs the client's action script: the action, member, host, port and cluster
// as arguments, the credentials through the environment only (GetExecEnv, F10), its output in
// the maintenance log. Exit 0 is done; anything else fails the step.
func (cluster *Cluster) runActionScript(m ActionMember, a DeployAction, script string) error {
	host, port := m.ScriptArgs()
	cmd := exec.Command(script, a.Kind, m.ActionName(), misc.Unbracket(host), port, cluster.Name)
	cmd.Env = append(cluster.GetExecEnv(),
		"REPMAN_ACTION="+a.Kind,
		"REPMAN_ACTION_PASS="+a.Pass,
		"REPMAN_ACTION_MEMBER="+m.ActionName(),
		"REPMAN_ACTION_MEMBER_KIND="+m.ActionKind(),
	)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModMaintenance, config.LvlInfo, "Action %s on %s: client script %s", a, m.ActionName(), cmd.String())
	out, err := cmd.CombinedOutput()
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line != "" {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModMaintenance, config.LvlInfo, "Action %s on %s: script: %s", a, m.ActionName(), line)
		}
	}
	return err
}

// actionRegistry holds the running actions and the failed members of a cluster, for the
// states. Bounded: one entry per running action, one per failed member (cleared when the
// member's next action succeeds).
type actionRegistry struct {
	mu      sync.Mutex
	seq     atomic.Int64
	running map[int64]*actionProgress
	failed  map[string]actionFailure
	refused map[string]actionFailure // per member: the guard skipped it (ERR00144)
}

type actionProgress struct {
	Action string
	Member string
	Step   string
	Since  time.Time
}

type actionFailure struct {
	Action string
	Member string
	Step   string
	Err    string
	LeftAs string
}

// actionRegistries maps a cluster to its registry (a package map keeps the Cluster struct
// untouched while the monitoring loop refactor changes it; one entry per cluster).
var actionRegistries sync.Map

func (cluster *Cluster) actionRegistry() *actionRegistry {
	if v, ok := actionRegistries.Load(cluster); ok {
		return v.(*actionRegistry)
	}
	v, _ := actionRegistries.LoadOrStore(cluster, &actionRegistry{running: map[int64]*actionProgress{}, failed: map[string]actionFailure{}, refused: map[string]actionFailure{}})
	return v.(*actionRegistry)
}

func (reg *actionRegistry) begin(a DeployAction) int64 {
	id := reg.seq.Add(1)
	reg.mu.Lock()
	reg.running[id] = &actionProgress{Action: a.String(), Since: time.Now()}
	reg.mu.Unlock()
	return id
}

func (reg *actionRegistry) progress(id int64, member, step string) {
	reg.mu.Lock()
	if p, ok := reg.running[id]; ok {
		p.Member, p.Step = member, step
	}
	reg.mu.Unlock()
}

func (reg *actionRegistry) end(id int64) {
	reg.mu.Lock()
	delete(reg.running, id)
	reg.mu.Unlock()
}

func (reg *actionRegistry) fail(a DeployAction, member, step string, err error, leftAs string) {
	reg.mu.Lock()
	reg.failed[member] = actionFailure{Action: a.String(), Member: member, Step: step, Err: err.Error(), LeftAs: leftAs}
	reg.mu.Unlock()
}

func (reg *actionRegistry) refuse(a DeployAction, member, reason string) {
	reg.mu.Lock()
	reg.refused[member] = actionFailure{Action: a.String(), Member: member, Err: reason}
	reg.mu.Unlock()
}

// resetRefused forgets the members the guard refused in earlier runs: each run's guard
// decides again, so ERR00144 says what the latest run refused.
func (reg *actionRegistry) resetRefused() {
	reg.mu.Lock()
	reg.refused = map[string]actionFailure{}
	reg.mu.Unlock()
}

func (reg *actionRegistry) clear(member string) {
	reg.mu.Lock()
	delete(reg.failed, member)
	delete(reg.refused, member)
	reg.mu.Unlock()
}

// checkActionStates raises CINF0043 per running action and ERR00143 per member a failed step
// left behind (maintenance domain, logged in the maintenance log; T3/T5).
func (cluster *Cluster) checkActionStates() {
	v, ok := actionRegistries.Load(cluster)
	if !ok {
		return
	}
	reg := v.(*actionRegistry)
	reg.mu.Lock()
	defer reg.mu.Unlock()
	for _, p := range reg.running {
		// keyed by member (state.BuildStateKey): two actions on two members are two states
		cluster.SetState("CINF0043", state.State{ErrType: config.LvlInfo, ErrDesc: fmt.Sprintf(clusterError["CINF0043"], p.Action, cluster.Name, p.Member, p.Step, p.Since.Format(time.RFC3339)), ErrFrom: "PROV", ServerUrl: p.Member})
	}
	for _, f := range reg.refused {
		cluster.SetState("ERR00144", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00144"], f.Action, f.Member, f.Err), ErrFrom: "PROV", ServerUrl: f.Member})
	}
	for _, f := range reg.failed {
		cluster.SetState("ERR00143", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00143"], f.Action, f.Member, f.Step, f.Err, f.LeftAs), ErrFrom: "PROV", ServerUrl: f.Member})
	}
}
