package cluster

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// fakeActionMember records its primitives in a shared trace.
type fakeActionMember struct {
	name     string
	down     bool
	trace    *[]string
	failStep string // "stop", "act" or "start": that primitive fails
	before   bool   // acts before its stop
	state    string // "running", "stopped": what Restore must leave
}

func (m *fakeActionMember) ActionName() string           { return m.name }
func (m *fakeActionMember) ActionKind() string           { return actionKindServer }
func (m *fakeActionMember) IsDown() bool                 { return m.down }
func (m *fakeActionMember) ScriptArgs() (string, string) { return "h-" + m.name, "3306" }
func (m *fakeActionMember) ActsBeforeStop(a DeployAction) bool {
	return m.before
}

func (m *fakeActionMember) do(step string, a DeployAction) error {
	*m.trace = append(*m.trace, fmt.Sprintf("%s:%s%s", m.name, step, passSuffix(a)))
	if m.failStep == step {
		return errors.New(step + " failed")
	}
	return nil
}

func passSuffix(a DeployAction) string {
	if a.Pass != "" {
		return "/" + a.Pass
	}
	return ""
}

func (m *fakeActionMember) Stop(a DeployAction) error {
	err := m.do("stop", a)
	if err == nil {
		m.state = "stopped"
	}
	return err
}
func (m *fakeActionMember) Act(a DeployAction) error { return m.do("act", a) }
func (m *fakeActionMember) Start(a DeployAction) error {
	err := m.do("start", a)
	if err == nil {
		m.state = "running"
	}
	return err
}
func (m *fakeActionMember) Restore(a DeployAction, failedStep string) string {
	*m.trace = append(*m.trace, m.name+":restore-after-"+failedStep)
	if m.state == "stopped" {
		m.state = "running" // started again on its previous definition
	}
	return m.state
}

// fakeRollingHost: the replicas are the members but the first, the master the first.
type fakeRollingHost struct {
	trace         *[]string
	noMove        bool
	switchErr     error
	currentMaster string
}

func (h *fakeRollingHost) replicas(members []ActionMember) []ActionMember { return members[1:] }
func (h *fakeRollingHost) master(members []ActionMember) ActionMember     { return members[0] }
func (h *fakeRollingHost) prepare(m ActionMember, wait bool) func() {
	*h.trace = append(*h.trace, m.ActionName()+":maintenance-on")
	return func() { *h.trace = append(*h.trace, m.ActionName()+":maintenance-off") }
}
func (h *fakeRollingHost) syncToMaster(m ActionMember) error {
	*h.trace = append(*h.trace, m.ActionName()+":sync")
	return nil
}
func (h *fakeRollingHost) switchoverAway(old ActionMember) (bool, error) {
	*h.trace = append(*h.trace, "switchover-away")
	return !h.noMove, h.switchErr
}
func (h *fakeRollingHost) switchoverBack() { *h.trace = append(*h.trace, "switchover-back") }
func (h *fakeRollingHost) isCurrentMaster(m ActionMember) bool {
	return m.ActionName() == h.currentMaster
}

func testRunner(trace *[]string, a DeployAction) (*actionRunner, *[]string) {
	var failures []string
	r := &actionRunner{
		action: a,
		logf:   func(string, string, ...interface{}) {},
		failed: func(member, step string, err error, leftAs string) {
			failures = append(failures, member+"@"+step+":"+leftAs)
		},
	}
	return r, &failures
}

func actionMembersFake(trace *[]string, names ...string) []ActionMember {
	out := make([]ActionMember, 0, len(names))
	for _, n := range names {
		out = append(out, &fakeActionMember{name: n, trace: trace, state: "running"})
	}
	return out
}

func TestRollingWorkflowOrderReplicasSwitchoverOldMasterSwitchoverBack(t *testing.T) {
	var trace []string
	r, _ := testRunner(&trace, DeployAction{Kind: ActionRestart})
	ms := actionMembersFake(&trace, "m", "r1", "r2")
	w := rollingSwitchoverWorkflow{host: &fakeRollingHost{trace: &trace}, policy: rollingPolicy{syncDownReplica: true}}
	if err := w.Run(r, ms); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"r1:maintenance-on", "r1:stop", "r1:act", "r1:start", "r1:sync", "r1:maintenance-off",
		"r2:maintenance-on", "r2:stop", "r2:act", "r2:start", "r2:sync", "r2:maintenance-off",
		"switchover-away",
		"m:maintenance-on", "m:stop", "m:act", "m:start", "m:sync", "m:maintenance-off",
		"switchover-back",
	}
	if strings.Join(trace, " ") != strings.Join(want, " ") {
		t.Errorf("sequence:\n got %v\nwant %v", trace, want)
	}
	if n := strings.Count(strings.Join(trace, " "), "switchover"); n != 2 {
		t.Errorf("two switchovers expected (away and back), got %d", n)
	}
}

func TestRollingWorkflowUpgradePassesRunOverAllReplicasThenOldMaster(t *testing.T) {
	var trace []string
	r, _ := testRunner(&trace, DeployAction{Kind: ActionUpgrade})
	ms := actionMembersFake(&trace, "m", "r1", "r2")
	w := rollingSwitchoverWorkflow{host: &fakeRollingHost{trace: &trace}, policy: rollingPolicy{passes: []string{"pull", "clean"}}}
	if err := w.Run(r, ms); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"r1:maintenance-on", "r1:stop/pull", "r1:act/pull", "r1:start/pull", "r1:sync", "r1:maintenance-off",
		"r2:maintenance-on", "r2:stop/pull", "r2:act/pull", "r2:start/pull", "r2:sync", "r2:maintenance-off",
		"r1:maintenance-on", "r1:stop/clean", "r1:act/clean", "r1:start/clean", "r1:sync", "r1:maintenance-off",
		"r2:maintenance-on", "r2:stop/clean", "r2:act/clean", "r2:start/clean", "r2:sync", "r2:maintenance-off",
		"switchover-away",
		"m:maintenance-on", "m:stop/pull", "m:act/pull", "m:start/pull", "m:sync",
		"m:stop/clean", "m:act/clean", "m:start/clean", "m:sync", "m:maintenance-off",
		"switchover-back",
	}
	if strings.Join(trace, " ") != strings.Join(want, " ") {
		t.Errorf("sequence:\n got %v\nwant %v", trace, want)
	}
}

func TestRollingWorkflowDownReplicaAndUnmovedMaster(t *testing.T) {
	var trace []string
	r, _ := testRunner(&trace, DeployAction{Kind: ActionRestart})
	ms := actionMembersFake(&trace, "m", "r1")
	ms[1].(*fakeActionMember).down = true
	// restart: a down replica is not touched but still awaited in sync; the master did not move
	w := rollingSwitchoverWorkflow{host: &fakeRollingHost{trace: &trace, noMove: true}, policy: rollingPolicy{syncDownReplica: true}}
	if err := w.Run(r, ms); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(trace, " "); got != "r1:sync switchover-away" {
		t.Errorf("got %q", got)
	}
	// reprovision: a down replica is skipped entirely
	trace = nil
	w.policy = rollingPolicy{}
	if err := w.Run(r, ms); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(trace, " "); got != "switchover-away" {
		t.Errorf("got %q", got)
	}
}

func TestMemberByMemberWorkflow(t *testing.T) {
	var trace []string
	r, _ := testRunner(&trace, DeployAction{Kind: ActionApplyConfig})
	ms := actionMembersFake(&trace, "valkey1", "memcached1")
	if err := (memberByMemberWorkflow{}).Run(r, ms); err != nil {
		t.Fatal(err)
	}
	want := "valkey1:stop valkey1:act valkey1:start memcached1:stop memcached1:act memcached1:start"
	if got := strings.Join(trace, " "); got != want {
		t.Errorf("got %q want %q", got, want)
	}
}

func TestActBeforeStopOrder(t *testing.T) {
	var trace []string
	r, _ := testRunner(&trace, DeployAction{Kind: ActionUpgrade})
	m := &fakeActionMember{name: "s1", trace: &trace, before: true, state: "running"}
	if err := (memberByMemberWorkflow{}).Run(r, []ActionMember{m}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(trace, " "); got != "s1:act s1:stop s1:start" {
		t.Errorf("got %q", got)
	}
}

func TestScriptReplacesTheActStep(t *testing.T) {
	var trace []string
	r, _ := testRunner(&trace, DeployAction{Kind: ActionRestart})
	r.scriptFor = func(kind string) string {
		if kind == actionKindServer {
			return "/opt/client/action.sh"
		}
		return ""
	}
	r.runScript = func(m ActionMember, a DeployAction, script string) error {
		trace = append(trace, m.ActionName()+":script "+script+" "+a.Kind)
		return nil
	}
	ms := actionMembersFake(&trace, "s1")
	if err := (memberByMemberWorkflow{}).Run(r, ms); err != nil {
		t.Fatal(err)
	}
	want := "s1:stop s1:script /opt/client/action.sh restart s1:start"
	if got := strings.Join(trace, " "); got != want {
		t.Errorf("got %q want %q", got, want)
	}
}

func TestFailedStepStopsTheWorkflowAndRestoresTheMember(t *testing.T) {
	for _, step := range []string{"stop", "act", "start"} {
		var trace []string
		r, failures := testRunner(&trace, DeployAction{Kind: ActionRestart})
		ms := actionMembersFake(&trace, "m", "r1", "r2")
		ms[1].(*fakeActionMember).failStep = step
		w := rollingSwitchoverWorkflow{host: &fakeRollingHost{trace: &trace}, policy: rollingPolicy{}}
		err := w.Run(r, ms)
		if err == nil {
			t.Fatalf("%s: a failed step must stop the workflow", step)
		}
		got := strings.Join(trace, " ")
		if strings.Contains(got, "r2:") || strings.Contains(got, "switchover") || strings.Contains(got, "m:stop") {
			t.Errorf("%s: the workflow went on after the failure: %s", step, got)
		}
		if !strings.Contains(got, "r1:restore-after-"+step) || !strings.Contains(got, "r1:maintenance-off") {
			t.Errorf("%s: the member was not restored and released: %s", step, got)
		}
		if len(*failures) != 1 || !strings.HasPrefix((*failures)[0], "r1@"+step) {
			t.Errorf("%s: ERR00143 must name the member and the step, got %v", step, *failures)
		}
		// as found: a failed stop or act leaves it running (stopped by the workflow, then
		// started again on its previous definition), never half-done
		if step != "start" && ms[1].(*fakeActionMember).state != "running" {
			t.Errorf("%s: member left %s", step, ms[1].(*fakeActionMember).state)
		}
	}
}

func TestSwitchoverFailureStopsBeforeTheOldMaster(t *testing.T) {
	var trace []string
	r, _ := testRunner(&trace, DeployAction{Kind: ActionRestart})
	ms := actionMembersFake(&trace, "m", "r1")
	w := rollingSwitchoverWorkflow{host: &fakeRollingHost{trace: &trace, switchErr: errors.New("no master")}, policy: rollingPolicy{}}
	if err := w.Run(r, ms); err == nil {
		t.Fatal("a failed switchover must stop the workflow")
	}
	if strings.Contains(strings.Join(trace, " "), "m:stop") {
		t.Error("the old master must not be touched after a failed switchover")
	}
}

func TestRollingPolicies(t *testing.T) {
	c := &Cluster{Conf: &config.Config{ProvOrchestrator: config.ConstOrchestratorOpenSVC}}
	if p := rollingPolicyFor(c, DeployAction{Kind: ActionRestart}); !p.syncDownReplica || !p.waitBinlogBackup || !p.oldMasterDownErr {
		t.Errorf("restart policy changed: %+v", p)
	}
	if p := rollingPolicyFor(c, DeployAction{Kind: ActionReprovision}); p.syncDownReplica || p.waitBinlogBackup || p.oldMasterDownErr {
		t.Errorf("reprovision policy changed: %+v", p)
	}
	if p := rollingPolicyFor(c, DeployAction{Kind: ActionUpgrade}); len(p.passes) != 2 || p.waitBinlogBackup || !p.oldMasterDownErr {
		t.Errorf("image upgrade policy changed: %+v", p)
	}
}

func TestOnPremiseUpgradePolicyKeepsOnePassAndTheBinlogWait(t *testing.T) {
	c := &Cluster{Conf: &config.Config{ProvOrchestrator: config.ConstOrchestratorOnPremise}}
	if p := rollingPolicyFor(c, DeployAction{Kind: ActionUpgrade}); len(p.passes) != 0 || !p.waitBinlogBackup || !p.oldMasterDownErr {
		t.Errorf("on-premise upgrade policy changed: %+v", p)
	}
}

// ownedMember is a server member with an owner cluster and a service name, for the guard.
type ownedMember struct {
	fakeActionMember
	owner   string
	service string
}

func (m *ownedMember) OwnerCluster() string { return m.owner }
func (m *ownedMember) ServiceKey() string   { return m.service }

// The shape found on dev3: the parent "dev3" monitors its child's db1 (AddChildServers), whose
// service name was computed with the parent's name: dev3/svc/db1, the parent master's service.
// The guard leaves it out silently (owned by dev3-child: the topology, no ERR00144), and
// refuses the real anomalies, a server whose service is another cluster's and a duplicate
// service; the others go on, and each refusal is an ERR00144 naming it.
func TestGuardRefusesAChildServerCarryingTheParentMastersService(t *testing.T) {
	var trace []string
	r, _ := testRunner(&trace, DeployAction{Kind: ActionReprovision})
	var refused []string
	r.refused = func(member, reason string) { refused = append(refused, member+": "+reason) }
	mk := func(name, owner, svc string) *ownedMember {
		return &ownedMember{fakeActionMember: fakeActionMember{name: name, trace: &trace, state: "running"}, owner: owner, service: svc}
	}
	master := mk("db1.dev3", "dev3", "dev3/svc/db1")
	replica := mk("db2.dev3", "dev3", "dev3/svc/db2")
	child := mk("db1.dev3-child", "dev3-child", "dev3/svc/db1")
	foreign := mk("db9.other", "dev3", "other/svc/db9")
	dup := mk("db2bis.dev3", "dev3", "dev3/svc/db2")
	kept := r.guard("dev3", []ActionMember{master, replica, child, foreign, dup})
	if len(kept) != 2 || kept[0] != ActionMember(master) || kept[1] != ActionMember(replica) {
		t.Fatalf("kept %v", kept)
	}
	if len(refused) != 2 || !strings.HasPrefix(refused[0], "db9.other: its service other/svc/db9") ||
		!strings.HasPrefix(refused[1], "db2bis.dev3: its service dev3/svc/db2 is the one of db2.dev3") {
		t.Errorf("refusals %v", refused)
	}
	// even if such a member reached the rolling loop as a replica while it is the master
	// (by its service), it is skipped and the others go on
	w := rollingSwitchoverWorkflow{host: &fakeRollingHost{trace: &trace, currentMaster: "db1.dev3-child"}, policy: rollingPolicy{}}
	trace, refused = nil, nil
	if err := w.Run(r, []ActionMember{master, child, replica}); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(trace, " ")
	if strings.Contains(got, "db1.dev3-child:") {
		t.Errorf("the member that is the current master was acted on as a replica: %s", got)
	}
	if !strings.Contains(got, "db2.dev3:stop") || len(refused) != 1 {
		t.Errorf("the other replica must go on and the refusal be recorded: %s %v", got, refused)
	}
}

// A parent's action list leaves its child's servers out (no ERR00144), and a refusal of an
// earlier run does not outlive the next run: ERR00144 cleared at the next action (it never
// did: a refused member never acts, so never succeeds).
func TestParentActionsLeaveChildServersOutAndRefusalsClear(t *testing.T) {
	c := &Cluster{Name: "dev3", Conf: &config.Config{}}
	own1 := &ServerMonitor{URL: "db1.dev3:3306", SourceClusterName: "dev3", ServiceName: "dev3/svc/db1", ClusterGroup: c}
	own2 := &ServerMonitor{URL: "db2.dev3:3306", SourceClusterName: "", ServiceName: "dev3/svc/db2", ClusterGroup: c}
	child := &ServerMonitor{URL: "db1.dev3-child:3306", SourceClusterName: "dev3-child", ServiceName: "dev3-child/svc/db1", ClusterGroup: c}
	c.Servers = serverList{own1, child, own2}
	members := c.serverActionMembers()
	if len(members) != 2 || members[0].ActionName() != own1.URL || members[1].ActionName() != own2.URL {
		names := []string{}
		for _, m := range members {
			names = append(names, m.ActionName())
		}
		t.Fatalf("members %v: the cluster's own servers only", names)
	}

	reg := c.actionRegistry()
	t.Cleanup(func() { actionRegistries.Delete(c) })
	reg.refuse(DeployAction{Kind: ActionRestart}, child.URL, "it belongs to cluster dev3-child, not to dev3")
	reg.resetRefused()
	if len(reg.refused) != 0 {
		t.Fatalf("a refusal of an earlier run survived the next run: %v", reg.refused)
	}
	// the delete path drops the registry
	c.releaseMonitors()
	if _, ok := actionRegistries.Load(c); ok {
		t.Fatal("a stopped cluster kept its action registry")
	}
}
