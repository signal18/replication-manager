// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// servicesOrch is an orchestrator whose database starts and stops succeed, except a stop of failStop.
type servicesOrch struct {
	*nullOrchestrator
	mu        sync.Mutex
	calls     []string
	failStop  string
	panicStop string
}

func (o *servicesOrch) Stop(d ServiceDescription, node string) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.nullOrchestrator.Stop(d, node)
	}
	s := o.cluster.serviceOf(d).server
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls = append(o.calls, "stop "+s.URL)
	if s.URL == o.failStop {
		return errors.New("the orchestrator refused the stop")
	}
	if s.URL == o.panicStop {
		panic("orchestrator client bug")
	}
	return nil
}

func (o *servicesOrch) Start(d ServiceDescription, node string) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.nullOrchestrator.Start(d, node)
	}
	s := o.cluster.serviceOf(d).server
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls = append(o.calls, "start "+s.URL)
	return nil
}

func (o *servicesOrch) called() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return strings.Join(o.calls, ", ")
}

// servicesCluster is a master and two replicas, running, on servicesOrch.
func servicesCluster(t *testing.T, failStop string) (*Cluster, *servicesOrch) {
	t.Helper()
	cl := startTestCluster(t)
	orch := &servicesOrch{nullOrchestrator: newNullOrchestrator(cl, ""), failStop: failStop}
	orch.unsupportedOrchestrator.orch = orch
	cl.Orchestrators = map[string]Orchestrator{"": orch}
	master := &ServerMonitor{URL: "db1:3306", Id: "1", State: stateMaster, Datadir: t.TempDir(), ClusterGroup: cl}
	r1 := &ServerMonitor{URL: "db2:3306", Id: "2", State: stateSlave, Datadir: t.TempDir(), ClusterGroup: cl}
	r2 := &ServerMonitor{URL: "db3:3306", Id: "3", State: stateSlave, Datadir: t.TempDir(), ClusterGroup: cl}
	// a child cluster's server shown in this cluster's topology: never this cluster's to start or stop
	child := &ServerMonitor{URL: "dwh1:3306", Id: "9", State: stateSlave, SourceClusterName: "c1-dwh", Datadir: t.TempDir(), ClusterGroup: cl}
	cl.Servers = serverList{master, r1, child, r2}
	cl.master = master
	return cl, orch
}

// waitRun waits for the cluster's last start or stop to end.
func waitRun(t *testing.T, cl *Cluster) ServicesRun {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if last, ok := cl.LastServicesRun(); ok && last.Done() {
			return last
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the run did not end")
	return ServicesRun{}
}

// TestStopServicesHoldThenStart: the failover is held before anything stops (failover-mode manual
// inside an intervention naming the stop), the replicas stop before the master, the hold stays
// while the services are down, and a start where every database comes back lifts it (the mode
// given back, the intervention ended).
func TestStopServicesHoldThenStart(t *testing.T) {
	cl, orch := servicesCluster(t, "")
	plan, err := cl.StopServices("carl", nil)
	if err != nil || plan.Action != "stop" || len(plan.Services) != 3 || plan.Services[2].Name != "db1:3306" {
		t.Fatalf("the plan, the master last: %+v %v", plan, err)
	}
	if hold := cl.ServicesHeld(); hold == nil || hold.By != "carl" || hold.FailoverModeBefore != "automatic" || !hold.OpenedIntervention {
		t.Fatalf("the hold: %+v", hold)
	}
	if !cl.Conf.Interactive || cl.Conf.FailMode != "manual" || !cl.IsIntervention || !strings.Contains(cl.InterventionCurrent.Reason, "stopped by carl") {
		t.Fatalf("failover-mode manual inside an intervention naming the stop: %v %s %+v", cl.Conf.Interactive, cl.Conf.FailMode, cl.InterventionCurrent)
	}
	last := waitRun(t, cl)
	if got := orch.called(); got != "stop db2:3306, stop db3:3306, stop db1:3306" {
		t.Fatalf("the replicas, then the master: %s", got)
	}
	for _, s := range last.Services {
		if s.Status != "stopped" {
			t.Fatalf("each stopped: %+v", s)
		}
	}
	if cl.ServicesHeld() == nil || !cl.Conf.Interactive {
		t.Fatal("the hold stays while the services are down")
	}
	// the monitor sees them failed; a start brings them back, the master first, and lifts the hold
	for _, s := range cl.Servers {
		s.State = stateFailed
	}
	if _, err := cl.StartServices("dana", nil); err != nil {
		t.Fatal(err)
	}
	waitRun(t, cl)
	if !strings.HasSuffix(orch.called(), "start db1:3306, start db2:3306, start db3:3306") {
		t.Fatalf("the master first: %s", orch.called())
	}
	// never lifted on the start's word: the monitor has to see every database server up
	cl.checkServicesHold()
	if h := cl.ServicesHeld(); h == nil || h.LiftAskedBy != "dana" || !cl.Conf.Interactive {
		t.Fatalf("held until the monitor sees them up: %+v", h)
	}
	cl.Servers[0].State = stateMaster
	cl.Servers[1].State = stateSlave
	cl.checkServicesHold()
	if cl.ServicesHeld() == nil {
		t.Fatal("db3 still failed: held")
	}
	cl.Servers[3].State = stateSlave
	cl.checkServicesHold()
	if cl.ServicesHeld() != nil || cl.Conf.Interactive || cl.Conf.FailMode != "automatic" || cl.IsIntervention {
		t.Fatalf("the hold lifted, the mode given back, the intervention ended: %v %s %v", cl.Conf.Interactive, cl.Conf.FailMode, cl.IsIntervention)
	}
}

// TestStopServicesFailsHalfWay: a stop that fails ends the run there, the services after it left
// running and said, the hold kept; a start where a database stays down keeps it too.
func TestStopServicesFailsHalfWay(t *testing.T) {
	cl, orch := servicesCluster(t, "db3:3306")
	if _, err := cl.StopServices("carl", nil); err != nil {
		t.Fatal(err)
	}
	last := waitRun(t, cl)
	if got := orch.called(); got != "stop db2:3306, stop db3:3306" {
		t.Fatalf("the stop ends at the failure, the master never stopped: %s", got)
	}
	want := map[string]string{"db2:3306": "stopped", "db3:3306": "failed", "db1:3306": "not_stopped"}
	for _, s := range last.Services {
		if s.Status != want[s.Name] {
			t.Fatalf("exactly what is stopped: %+v", last.Services)
		}
	}
	if cl.ServicesHeld() == nil || !cl.Conf.Interactive {
		t.Fatal("the hold stays after a failed stop")
	}
	// a start that leaves a database down (the caller may not start db2) keeps the hold
	cl.Servers[1].State = stateFailed
	if _, err := cl.StartServices("dana", func(path string) bool { return path != "/servers/2/actions/start" }); err != nil {
		t.Fatal(err)
	}
	waitRun(t, cl)
	for _, s := range cl.Servers {
		s.State = stateSlave
	}
	cl.Servers[0].State = stateMaster
	cl.checkServicesHold()
	if h := cl.ServicesHeld(); h == nil || h.LiftAskedBy != "" || !cl.Conf.Interactive {
		t.Fatalf("a database not started: no lift asked, the hold stays: %+v", h)
	}
}

// TestServicesReadTheFailedChecks: a stopped master reading Master while its checks fail is down
// for the start (started), for the stop (not running) and for the lift (held until it answers).
func TestServicesReadTheFailedChecks(t *testing.T) {
	cl, orch := servicesCluster(t, "")
	cl.Conf.MaxFail = 5
	if _, err := cl.StopServices("carl", nil); err != nil {
		t.Fatal(err)
	}
	waitRun(t, cl)
	// the replicas down, the master's checks failing, its state still Master
	cl.Servers[1].State, cl.Servers[3].State = stateFailed, stateFailed
	cl.Servers[0].FailCount = 42
	plan, _ := cl.servicesStopPlan(nil)
	if plan[len(plan)-1].Name != "db1:3306" || plan[len(plan)-1].Status != "skipped" {
		t.Fatalf("the master's failed checks: not running for the stop: %+v", plan)
	}
	if _, err := cl.StartServices("dana", nil); err != nil {
		t.Fatal(err)
	}
	waitRun(t, cl)
	if !strings.HasSuffix(orch.called(), "start db1:3306, start db2:3306, start db3:3306") {
		t.Fatalf("the master started first although it reads Master: %s", orch.called())
	}
	// a replica back, the master still failing its checks: held
	cl.Servers[1].State, cl.Servers[3].State = stateSlave, stateSlave
	cl.checkServicesHold()
	if cl.ServicesHeld() == nil || !cl.Conf.Interactive {
		t.Fatal("the master's checks still fail: held")
	}
	cl.Servers[0].FailCount = 0
	cl.checkServicesHold()
	if cl.ServicesHeld() != nil {
		t.Fatal("every database answers: lifted")
	}
}

// TestStopServicesRefused: refused before anything changes: a running service the caller may not
// stop, a failover running; and nothing is held.
func TestStopServicesRefused(t *testing.T) {
	cl, orch := servicesCluster(t, "")
	if _, err := cl.StopServices("carl", func(path string) bool { return path != "/servers/1/actions/stop" }); !errors.Is(err, ErrServicesStopRefused) ||
		!strings.Contains(err.Error(), "database db1:3306 (the db-stop grant)") {
		t.Fatalf("a server the caller may not stop: %v", err)
	}
	cl.StateMachine.SetFailoverState()
	if _, err := cl.StopServices("carl", nil); !errors.Is(err, ErrServicesStopRefused) {
		t.Fatalf("a failover running: %v", err)
	}
	cl.StateMachine.RemoveFailoverState()
	if orch.called() != "" || cl.ServicesHeld() != nil || cl.Conf.Interactive || cl.IsIntervention {
		t.Fatalf("nothing stopped, nothing held: %s %v", orch.called(), cl.IsIntervention)
	}
}

// TestServicesHoldKept: while the services are held, failover-mode set back to automatic (a reload,
// a setting, a restart reading an /etc value) is set manual again at the next tick; after a restart
// the hold comes back from interventions.json; ending the intervention by hand drops it, the mode
// left as it is.
func TestServicesHoldKept(t *testing.T) {
	cl, _ := servicesCluster(t, "")
	if _, err := cl.StopServices("carl", nil); err != nil {
		t.Fatal(err)
	}
	waitRun(t, cl)
	cl.SetInteractive(false) // a reload or a setting
	cl.checkServicesHold()
	if !cl.Conf.Interactive || cl.Conf.FailMode != "manual" {
		t.Fatal("manual again while held")
	}
	// a restart: the configuration says automatic, the intervention's record says held
	restarted := &Cluster{Name: "c1", Conf: &config.Config{WorkingDir: cl.WorkingDir, FailMode: "automatic"}, WorkingDir: cl.WorkingDir, StateMachine: cl.StateMachine}
	restarted.LoadInterventionHistory()
	if h := restarted.ServicesHeld(); h == nil || h.By != "carl" || h.FailoverModeBefore != "automatic" {
		t.Fatalf("the hold across a restart: %+v", h)
	}
	restarted.checkServicesHold()
	if !restarted.Conf.Interactive {
		t.Fatal("manual again after the restart")
	}
	// ended by hand: the hold dropped, the mode left manual, never set again
	if err := restarted.EndIntervention("dana"); err != nil {
		t.Fatal(err)
	}
	restarted.SetInteractive(false)
	restarted.checkServicesHold()
	if restarted.ServicesHeld() != nil || restarted.Conf.Interactive {
		t.Fatal("no hold once its intervention is ended")
	}
}

// TestServicesHoldNamedInOperatorIntervention: a stop inside an operator's intervention keeps it
// (the start does not end it), and its WARN0173 names the stop as well.
func TestServicesHoldNamedInOperatorIntervention(t *testing.T) {
	cl, _ := servicesCluster(t, "")
	if err := cl.StartIntervention("olga", "disk change", "cluster"); err != nil {
		t.Fatal(err)
	}
	if _, err := cl.StopServices("carl", nil); err != nil {
		t.Fatal(err)
	}
	waitRun(t, cl)
	cl.StateMachine.CurState = state.NewMap() // a new tick
	cl.CheckInterventionSchedule()
	if st := (*cl.StateMachine.CurState)["WARN0173"]; !strings.Contains(st.ErrDesc, "disk change; cluster services stopped by carl: failover held") {
		t.Fatalf("the state names the stop: %+v", st)
	}
	for _, s := range cl.Servers {
		s.State = stateFailed
	}
	if _, err := cl.StartServices("dana", nil); err != nil {
		t.Fatal(err)
	}
	waitRun(t, cl)
	for _, s := range cl.Servers {
		s.State = stateSlave
	}
	cl.Servers[0].State = stateMaster
	cl.checkServicesHold()
	if cl.ServicesHeld() != nil || !cl.IsIntervention || cl.InterventionCurrent.User != "olga" || cl.Conf.Interactive {
		t.Fatalf("the hold lifted, the operator's intervention kept: %v %+v", cl.IsIntervention, cl.InterventionCurrent)
	}
}

// TestServicesHoldSerialized: a lift a new stop withdrew is never applied, and ticks racing stops
// never leave a hold with the failover gate open.
func TestServicesHoldSerialized(t *testing.T) {
	cl, _ := servicesCluster(t, "")
	if _, err := cl.StopServices("carl", nil); err != nil {
		t.Fatal(err)
	}
	waitRun(t, cl)
	cl.askServicesHoldLift("dana") // every database answers (their states untouched): the next tick would lift
	if err := cl.holdServices("erin"); err != nil {
		t.Fatal(err)
	}
	cl.checkServicesHold()
	if h := cl.ServicesHeld(); h == nil || h.LiftAskedBy != "" || !cl.Conf.Interactive {
		t.Fatalf("a new stop withdrew the lift: held: %+v", h)
	}
	cl.askServicesHoldLift("dana")
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); cl.checkServicesHold() }()
		go func() { defer wg.Done(); _ = cl.holdServices("erin") }()
	}
	wg.Wait()
	cl.servicesHoldMu.Lock()
	held, gate := cl.ServicesHeld(), cl.Conf.Interactive
	cl.servicesHoldMu.Unlock()
	if held != nil && !gate {
		t.Fatal("a hold with failover-mode automatic")
	}
}

// TestServicesSeenUpNoMaster: with no master known, every server of the cluster's own answers
// (at least one), a child's server aside.
func TestServicesSeenUpNoMaster(t *testing.T) {
	cl, _ := servicesCluster(t, "")
	cl.master = nil
	if !cl.servicesSeenUp() {
		t.Fatal("every server answers: up")
	}
	cl.Servers[2].State = stateFailed // the child's: not this cluster's
	if !cl.servicesSeenUp() {
		t.Fatal("a child's server down: still up")
	}
	cl.Servers[1].FailCount = 3
	if cl.servicesSeenUp() {
		t.Fatal("a server's last check failed: not up")
	}
	cl.Servers = serverList{cl.Servers[2]}
	if cl.servicesSeenUp() {
		t.Fatal("no server of its own: never up")
	}
}

// TestInterventionEndWaitsForTheHold: an operator's intervention past its scheduled end is kept
// while it carries a stop's hold, and ends at the first tick after the hold is lifted.
func TestInterventionEndWaitsForTheHold(t *testing.T) {
	cl, _ := servicesCluster(t, "")
	if err := cl.StartInterventionAt("olga", "disk change", "cluster", time.Now(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := cl.StopServices("carl", nil); err != nil {
		t.Fatal(err)
	}
	waitRun(t, cl)
	cl.InterventionCurrent.AutoEndAt = time.Now().Add(-time.Minute)
	cl.CheckInterventionSchedule()
	if !cl.IsIntervention || cl.ServicesHeld() == nil {
		t.Fatal("the scheduled end waits for the hold")
	}
	cl.askServicesHoldLift("dana")
	cl.checkServicesHold()
	cl.CheckInterventionSchedule()
	if cl.IsIntervention || cl.ServicesHeld() != nil {
		t.Fatal("the hold lifted: the scheduled end applies")
	}
}

// TestStopServicesSkipsMaintenanceAndPanics: a server in maintenance is left to its operator; a stop
// that panics fails that service and ends the run, the process alive and the hold kept.
func TestStopServicesSkipsMaintenanceAndPanics(t *testing.T) {
	cl, orch := servicesCluster(t, "")
	orch.panicStop = "db3:3306"
	cl.Servers[1].IsMaintenance = true
	plan, err := cl.StopServices("carl", nil)
	if err != nil || plan.Services[0].Name != "db2:3306" || plan.Services[0].Status != "skipped" || !strings.Contains(plan.Services[0].Detail, "maintenance") {
		t.Fatalf("maintenance skipped: %+v %v", plan, err)
	}
	last := waitRun(t, cl)
	if got := orch.called(); got != "stop db3:3306" {
		t.Fatalf("db2 never stopped, the run ended at db3's panic: %s", got)
	}
	if last.Services[1].Status != "failed" || !strings.Contains(last.Services[1].Detail, "panic") || last.Services[2].Status != "not_stopped" {
		t.Fatalf("the panic is the service's failure: %+v", last.Services)
	}
	if cl.ServicesHeld() == nil || !cl.Conf.Interactive {
		t.Fatal("the hold stays")
	}
}

// TestServicesHoldNeverWaitsTheMonitor: while a stop or a start holds the hold's lock, the tick's
// check returns at once and leaves the hold as it is.
func TestServicesHoldNeverWaitsTheMonitor(t *testing.T) {
	cl, _ := servicesCluster(t, "")
	if _, err := cl.StopServices("carl", nil); err != nil {
		t.Fatal(err)
	}
	waitRun(t, cl)
	cl.askServicesHoldLift("dana")
	cl.servicesHoldMu.Lock()
	done := make(chan struct{})
	go func() { cl.checkServicesHold(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the tick waited on the hold's lock")
	}
	cl.servicesHoldMu.Unlock()
	if cl.ServicesHeld() == nil {
		t.Fatal("skipped this tick: still held")
	}
	cl.checkServicesHold()
	if cl.ServicesHeld() != nil {
		t.Fatal("the next tick lifts it")
	}
}
