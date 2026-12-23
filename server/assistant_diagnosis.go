// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/signal18/replication-manager/cluster"
	assistantwire "github.com/signal18/replication-manager/plugins/assistant/wire"
)

// The diagnosis of a cluster's state (ASSISTANT_PLUGIN.md § The state of a cluster): what the
// monitor sees of each database server, proxy and app, correlated with what the cluster's
// orchestrator observes of its service, by deterministic rules, before any model. Each rule says
// what it concludes and the facts it rests on; several may fire, the most severe first.

// assistantServiceReadTimeout bounds the reads of the orchestrator a question makes: a slow or
// unreachable orchestrator delays the answer by this much at most, never the monitor (the reads
// run beside it, in the question's request). A variable for the tests.
var assistantServiceReadTimeout = 4 * time.Second

// assistantObserving counts, by cluster, the reads of its orchestrator still running. A question
// starts none while the previous round has not all returned: an orchestrator call that hangs
// leaves at most one round of goroutines per cluster behind, never one per question (F4).
var assistantObserving sync.Map // cluster name -> *atomic.Int32

// assistantUnit is a database server, a proxy or an app: the monitor's state of it and what the
// orchestrator observes of its service.
type assistantUnit struct {
	name        string // a server's or proxy's URL, an app's name
	state       string // the monitor's state
	down        bool   // the monitor does not reach it
	maintenance bool
	replica     bool   // a database server that replicates
	service     string // its service's name on the orchestrator
	observed    bool   // the orchestrator told its instances (none: the service does not exist)
	instances   []cluster.ServiceInstance
	readErr     error // the orchestrator's read failed (a refusal, a timeout), never "not supported"
}

// running: an instance of its service runs, or is on its way up.
func (u assistantUnit) running() bool {
	for _, i := range u.instances {
		if i.Running() {
			return true
		}
	}
	return false
}

// stoppedByOrchestrator: the orchestrator observes no instance of its service running.
func (u assistantUnit) stoppedByOrchestrator() bool { return u.observed && !u.running() }

// stoppedOnPurpose: every instance was stopped on purpose (a stop, not a crash).
func (u assistantUnit) stoppedOnPurpose() bool {
	if len(u.instances) == 0 {
		return false
	}
	for _, i := range u.instances {
		if !i.Stopped {
			return false
		}
	}
	return true
}

// stoppedWords says how its service is not running: absent from the orchestrator (no instance),
// stopped on purpose, or stopped.
func (u assistantUnit) stoppedWords() string {
	switch {
	case len(u.instances) == 0:
		return "absent from the orchestrator"
	case u.stoppedOnPurpose():
		return "stopped on purpose on the orchestrator"
	}
	return "stopped on the orchestrator"
}

// serviceText is what the orchestrator observes of its service, in a few words per instance.
func (u assistantUnit) serviceText() string {
	if !u.observed {
		if u.readErr != nil {
			return "service " + u.service + " not read: " + assistantCut(u.readErr.Error())
		}
		return ""
	}
	if len(u.instances) == 0 {
		return "service " + u.service + ": no instance on the orchestrator"
	}
	var parts []string
	for _, i := range u.instances {
		p := fmt.Sprintf("on %s %s", assistantOr(i.Node, "a node"), assistantOr(i.Avail, "n/a"))
		var flags []string
		if i.MonitorState != "" && i.MonitorState != "idle" {
			flags = append(flags, i.MonitorState)
		}
		if i.Stopped {
			flags = append(flags, "stopped on purpose")
		}
		if i.Frozen {
			flags = append(flags, "frozen")
		}
		if i.Provisioned == "false" {
			flags = append(flags, "not provisioned")
		}
		if len(flags) > 0 {
			p += " (" + strings.Join(flags, ", ") + ")"
		}
		parts = append(parts, p)
	}
	return "service " + u.service + " " + strings.Join(parts, ", ")
}

// assistantFacts are the facts a cluster's diagnosis rests on.
type assistantFacts struct {
	cluster      string
	orchestrator string // its name and type
	orchErr      error  // the orchestrator does not answer (its Check)
	databases    []assistantUnit
	proxies      []assistantUnit
	apps         []assistantUnit
	master       string // the master's URL, "" when none is known
	manual       bool   // failover-mode manual: an operator fails over
	failLimit    int
	failCount    int
	inFailover   bool
	lastCrash    *cluster.Crash
	connErrors   map[string]string     // the monitor's last connection error of a server (WARN0171), by URL
	hold         *cluster.ServicesHold // the cluster's services stopped on purpose: its failover held
}

// assistantReadFacts reads the cluster's facts: the monitor's state of each unit, and what the
// orchestrator observes of each one's service, all read at once within
// assistantServiceReadTimeout; a read not back in time is said, never waited for.
func assistantReadFacts(cl *cluster.Cluster, states []assistantwire.State) assistantFacts {
	f := assistantFacts{cluster: cl.Name, connErrors: map[string]string{}, lastCrash: cl.LatestCrash(), failCount: cl.GetFailoverCtr(),
		hold: cl.ServicesHeld()}
	if cl.GetStateMachine() != nil {
		f.inFailover = cl.IsInFailover()
	}
	if cl.Conf != nil {
		f.manual, f.failLimit = cl.Conf.Interactive, cl.Conf.FailLimit
	}
	if m := cl.GetMaster(); m != nil {
		f.master = m.URL
	}
	for _, st := range states {
		if code, on, _ := strings.Cut(st.Code, "@"); code == "WARN0171" && on != "" {
			f.connErrors[on] = st.Message
		}
	}
	for _, s := range cl.GetServers() {
		if s == nil {
			continue
		}
		f.databases = append(f.databases, assistantUnit{name: s.URL, state: s.State, down: s.IsDown(), maintenance: s.IsMaintenance,
			replica: s.State == "Slave" || s.State == "SlaveLate" || s.State == "SlaveErr", service: s.GetServiceName()})
	}
	for _, p := range cl.GetProxies() {
		if p != nil {
			f.proxies = append(f.proxies, assistantUnit{name: p.GetURL(), state: p.GetState(), down: p.IsDown(), service: p.GetServiceName()})
		}
	}
	for _, a := range cl.GetAppsCopy() {
		if a != nil {
			f.apps = append(f.apps, assistantUnit{name: a.Name, state: a.State, down: a.IsDown(), service: a.GetServiceName()})
		}
	}
	orch := cl.Orchestrator()
	f.orchestrator = orch.Name() + " (" + orch.Type() + ")"
	assistantObserve(orch, &f)
	return f
}

// assistantObserve reads, in parallel and within assistantServiceReadTimeout, whether the
// orchestrator answers and what it observes of each unit's service. An orchestrator that does not
// tell (ErrOrchestratorNotSupported) leaves the units unobserved: the monitor's state is all there is.
func assistantObserve(orch cluster.Orchestrator, f *assistantFacts) {
	units := make([]*assistantUnit, 0, len(f.databases)+len(f.proxies)+len(f.apps))
	for _, list := range [][]assistantUnit{f.databases, f.proxies, f.apps} {
		for i := range list {
			if list[i].service != "" {
				units = append(units, &list[i])
			}
		}
	}
	type read struct {
		i         int
		instances []cluster.ServiceInstance
		err       error
	}
	c, _ := assistantObserving.LoadOrStore(f.cluster, new(atomic.Int32))
	inFlight := c.(*atomic.Int32)
	if !inFlight.CompareAndSwap(0, int32(len(units)+1)) {
		f.orchErr = errors.New("a previous read of the orchestrator has not returned yet")
		return
	}
	results := make(chan read, len(units)+1) // buffered: a read back late never blocks
	go func() {
		defer inFlight.Add(-1)
		results <- read{i: -1, err: orch.Check()}
	}()
	for i, u := range units {
		go func(i int, service string) {
			defer inFlight.Add(-1)
			in, err := orch.Instances(cluster.ServiceDescription{ServiceName: service})
			results <- read{i: i, instances: in, err: err}
		}(i, u.service)
	}
	deadline := time.NewTimer(assistantServiceReadTimeout)
	defer deadline.Stop()
	pending := map[int]bool{-1: true}
	for i := range units {
		pending[i] = true
	}
	for len(pending) > 0 {
		select {
		case r := <-results:
			delete(pending, r.i)
			switch {
			case r.i == -1:
				if r.err != nil && !errors.Is(r.err, cluster.ErrOrchestratorNotSupported) {
					f.orchErr = r.err
				}
			case r.err == nil:
				units[r.i].observed, units[r.i].instances = true, r.instances
			case !errors.Is(r.err, cluster.ErrOrchestratorNotSupported):
				units[r.i].readErr = r.err
			}
		case <-deadline.C:
			for i := range pending {
				if i >= 0 {
					units[i].readErr = fmt.Errorf("no answer within %s", assistantServiceReadTimeout)
				} else if f.orchErr == nil {
					f.orchErr = fmt.Errorf("no answer within %s", assistantServiceReadTimeout)
				}
			}
			return
		}
	}
}

// assistantDiagnosis is a conclusion of the rules: its severity (0 the most severe), its text
// with the facts it rests on.
type assistantDiagnosis struct {
	severity int
	text     string
}

// assistantDiagnose applies the rules to the facts, the most severe first.
func assistantDiagnose(f assistantFacts) []assistantDiagnosis {
	var out []assistantDiagnosis
	add := func(sev int, format string, args ...any) {
		out = append(out, assistantDiagnosis{severity: sev, text: fmt.Sprintf(format, args...)})
	}
	if h := f.hold; h != nil {
		line := fmt.Sprintf("The services of %s were stopped on purpose by %s at %s: its failover is held (failover-mode manual, was %s) until a start of its services brings every database server back.",
			f.cluster, h.By, h.At.UTC().Format("2006-01-02 15:04 UTC"), assistantOr(h.FailoverModeBefore, "not set"))
		if h.LiftAskedBy != "" {
			line += fmt.Sprintf(" The start by %s at %s went through: the hold is lifted once the monitor sees every database server up.",
				h.LiftAskedBy, h.LiftAskedAt.UTC().Format("2006-01-02 15:04 UTC"))
		}
		add(0, "%s", line)
	}
	if f.orchErr != nil {
		add(0, "The orchestrator %s does not answer (%s): the state of the services could not be read from it.",
			f.orchestrator, assistantCut(f.orchErr.Error()))
	}
	var down, downStopped, downRunning []assistantUnit
	for _, u := range f.databases {
		if u.down {
			down = append(down, u)
			switch {
			case u.stoppedByOrchestrator():
				downStopped = append(downStopped, u)
			case u.observed && u.running():
				downRunning = append(downRunning, u)
			}
		}
	}
	all := len(f.databases) > 0 && len(down) == len(f.databases)
	// a failed master while replicas run: what the failover settings do, before the per-server lines
	if !all && f.master != "" {
		for _, u := range f.databases {
			if u.name != f.master || !u.down {
				continue
			}
			replicas := 0
			for _, r := range f.databases {
				if r.replica && !r.down {
					replicas++
				}
			}
			if replicas == 0 {
				break
			}
			mode := "automatic: repman elects and promotes a replica"
			if f.manual {
				mode = "manual: repman waits for an operator to fail over"
			}
			text := fmt.Sprintf("The master %s is %s while %d replicas run: failover territory. failover-mode is %s; %d failovers done",
				u.name, u.state, replicas, mode, f.failCount)
			if f.failLimit > 0 {
				text += fmt.Sprintf(" of failover-limit %d", f.failLimit)
			}
			if f.inFailover {
				text += "; a failover is running now"
			}
			add(1, "%s.", text)
		}
	}
	switch {
	case all && len(downStopped) == len(down):
		cause := "stopped on the orchestrator"
		switch {
		case assistantEvery(downStopped, func(u assistantUnit) bool { return len(u.instances) == 0 }):
			cause = "absent from the orchestrator (not provisioned, or removed)"
		case assistantEvery(downStopped, assistantUnit.stoppedOnPurpose):
			cause = "stopped on purpose on the orchestrator"
		}
		add(0, "Every database server of %s is down because its service is %s: not a database crash. %s.",
			f.cluster, cause, assistantUnitsText(downStopped))
	case all && len(downRunning) == len(down):
		add(0, "Every database server of %s is down while its service runs on the orchestrator: the databases do not answer, "+
			"a network or a credential problem. %s.%s", f.cluster, assistantUnitsText(downRunning), assistantConnErrors(f, down))
	case all:
		add(0, "Every database server of %s is down.%s%s", f.cluster, assistantObservedOrNot(down), assistantConnErrors(f, down))
	default:
		for _, u := range downStopped {
			add(1, "%s is %s because its service is %s: %s.", u.name, u.state, u.stoppedWords(), u.serviceText())
		}
		for _, u := range downRunning {
			add(1, "%s is %s while its service runs on the orchestrator: it does not answer. %s.%s", u.name, u.state,
				u.serviceText(), assistantConnErrors(f, []assistantUnit{u}))
		}
	}
	for _, list := range [][]assistantUnit{f.proxies, f.apps} {
		for _, u := range list {
			if u.down && u.stoppedByOrchestrator() {
				add(1, "%s is %s because its service is %s: %s.", u.name, assistantOr(u.state, "down"), u.stoppedWords(), u.serviceText())
			}
		}
	}
	for _, list := range [][]assistantUnit{f.databases, f.proxies, f.apps} {
		for _, u := range list {
			for _, i := range u.instances {
				switch {
				case i.Frozen:
					add(2, "%s: its service is frozen on %s: the orchestrator neither starts nor stops it until it is thawed.", u.name, assistantOr(i.Node, "a node"))
				case strings.HasSuffix(i.MonitorState, "failed"):
					add(1, "%s: its service is in %q on %s on the orchestrator.", u.name, i.MonitorState, assistantOr(i.Node, "a node"))
				}
			}
			if u.maintenance {
				add(3, "%s is in maintenance.", u.name)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].severity < out[j].severity })
	return out
}

// assistantEvery: every unit passes.
func assistantEvery(units []assistantUnit, ok func(assistantUnit) bool) bool {
	for _, u := range units {
		if !ok(u) {
			return false
		}
	}
	return len(units) > 0
}

// assistantUnitsText names the units and what the orchestrator observes of their service.
func assistantUnitsText(units []assistantUnit) string {
	var parts []string
	for _, u := range units {
		parts = append(parts, u.name+" "+u.state+", "+u.serviceText())
	}
	return strings.Join(parts, "; ")
}

// assistantObservedOrNot says what the orchestrator told of the units, when it told nothing.
func assistantObservedOrNot(units []assistantUnit) string {
	for _, u := range units {
		if u.observed {
			return " " + assistantUnitsText(units) + "."
		}
	}
	return " The orchestrator does not tell the state of their services."
}

// assistantConnErrors quotes the monitor's last connection error of the units, the first one.
func assistantConnErrors(f assistantFacts, units []assistantUnit) string {
	for _, u := range units {
		if e, ok := f.connErrors[u.name]; ok {
			return " The monitor's last connection error: " + assistantCut(e)
		}
	}
	return ""
}

// assistantStartable: a unit is down because its service is stopped on the orchestrator, and its
// service exists there (a start, not a provision); or the services were stopped on purpose (a
// stop's hold: the start lifts it).
func assistantStartable(f assistantFacts) bool {
	if f.hold != nil {
		return true
	}
	for _, list := range [][]assistantUnit{f.databases, f.proxies, f.apps} {
		for _, u := range list {
			if u.down && u.stoppedByOrchestrator() && len(u.instances) > 0 {
				return true
			}
		}
	}
	return false
}

// assistantStartPageLabel is the suggestion to start the services from the cluster's page: what
// the answer offers when the user may not launch cluster-start (assistantClusterState).
func assistantStartPageLabel(clusterName string) string {
	return "Start the services of " + clusterName + " from its page"
}

// assistantDiagnosisActions are the actions the diagnosis suggests: the cluster's page, where the
// services are started, provisioned or thawed (assistantClusterState makes the start a card to
// launch, cluster-start, when the user may).
func assistantDiagnosisActions(f assistantFacts) []assistantwire.Action {
	absent, frozen := false, false
	for _, list := range [][]assistantUnit{f.databases, f.proxies, f.apps} {
		for _, u := range list {
			if u.down && u.observed && len(u.instances) == 0 {
				absent = true
			}
			for _, i := range u.instances {
				frozen = frozen || i.Frozen
			}
		}
	}
	var out []assistantwire.Action
	if assistantStartable(f) {
		act := assistantDialogAction(assistantwire.FlowOpenCluster, f.cluster)
		act.Label = assistantStartPageLabel(f.cluster)
		out = append(out, act)
	}
	if absent {
		act := assistantDialogAction(assistantwire.FlowOpenCluster, f.cluster)
		act.Label = "Provision the services of " + f.cluster + " from its page (Provision Cluster)"
		out = append(out, act)
	}
	if frozen {
		act := assistantDialogAction(assistantwire.FlowOpenCluster, f.cluster)
		act.Label = "Thaw the frozen services of " + f.cluster + " from its page"
		out = append(out, act)
	}
	return out
}
