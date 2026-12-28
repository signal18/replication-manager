// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
)

// The start of a cluster's services (POST /api/clusters/{clusterName}/services/actions/start, the
// MCP tool cluster-start): every service that is not running, through its own start, in order.
// Design: doc/implementation/cluster/CLUSTER_SERVICES_START.md.

// ErrServicesBusy: a start or a stop of the cluster's services is already running.
var ErrServicesBusy = errors.New("a start or a stop of the cluster's services is already running")

// ServicesRun is a start or a stop of the cluster's services: which, who asked, when, and each
// service's outcome. The cluster keeps the last one (LastServicesRun); one runs at a time.
type ServicesRun struct {
	Action   string       `json:"action"` // start, stop
	By       string       `json:"by"`
	Started  time.Time    `json:"started"`
	Finished time.Time    `json:"finished,omitzero"`
	Services []ServiceRun `json:"services"`
}

// ServiceRun is one service of a start or a stop and its outcome. Status: pending (waits its turn),
// starting or stopping, started or stopped (its call returned without error: the monitor sees it
// change), failed (the call returned an error: Detail), skipped (not started or stopped: Detail
// says why), running (a start's service that already runs, nothing to do), not_stopped (a stop's
// service after an earlier failure: it still runs).
type ServiceRun struct {
	Kind   string `json:"kind"` // database, proxy, app
	Name   string `json:"name"` // the server's or proxy's URL, the app's name
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
	// Path is the service's own start in the REST API, relative to the cluster
	// (/servers/{id}/actions/start): the right a caller needs to start it, and what an operator
	// replays to start it alone (F11).
	Path string `json:"path"`
}

// Done: the start has finished.
func (s ServicesRun) Done() bool { return !s.Finished.IsZero() }

// servicesStartPlan lists the cluster's services in their start order, each pending, running or
// skipped. Only a failed service is started: a suspect one, or one whose login fails, may run
// (and an orchestrated start restarts a running service). The order: the database servers first (the master as last known, else the preferred masters,
// before the others: the cluster comes back on its master, never an election among replicas
// started first), then the proxies (their backends up), then the apps (their databases and
// proxies up). may tells whether the caller may start a service (the right of its own start,
// Path); a service it may not is skipped.
func (cluster *Cluster) servicesStartPlan(may func(path string) bool) []ServiceRun {
	out := []ServiceRun{}
	add := func(kind, name, path string, running bool, why string) {
		s := ServiceRun{Kind: kind, Name: name, Path: path, Status: "pending"}
		switch {
		case running:
			s.Status = "running"
		case why != "":
			s.Status, s.Detail = "skipped", why
		case may != nil && !may(path):
			s.Status, s.Detail = "skipped", "you may not start it (that needs the "+map[string]string{
				"database": config.GrantDBStart, "proxy": config.GrantProxyStart, "app": config.GrantAppStart}[kind]+" grant)"
		}
		out = append(out, s)
	}
	servers := cluster.GetServers()
	first := map[string]bool{}
	if m := cluster.GetMaster(); m != nil {
		first[m.URL] = true
	} else if cluster.Conf != nil {
		for _, p := range strings.Split(cluster.Conf.PrefMaster, ",") {
			if p = strings.TrimSpace(p); p != "" {
				first[p] = true
			}
		}
	}
	for _, pass := range []bool{true, false} {
		for _, s := range servers {
			// a child cluster's server shown here (AddChildServers) is the child's: never started here
			if s == nil || first[s.URL] != pass || !cluster.ownsServer(s) {
				continue
			}
			why := ""
			if s.IsMaintenance {
				why = "in maintenance: take it out of maintenance, or start it alone"
			}
			add("database", s.URL, "/servers/"+s.Id+"/actions/start", !cluster.DatabaseDown(s), why)
		}
	}
	for _, p := range cluster.GetProxies() {
		if p != nil {
			add("proxy", p.GetURL(), "/proxies/"+p.GetId()+"/actions/start", p.GetState() != stateFailed, "")
		}
	}
	for _, a := range cluster.GetAppsCopy() {
		if a == nil {
			continue
		}
		why := ""
		if !a.HasProvisionCookie() {
			why = "not provisioned: provision it first"
		}
		add("app", a.Name, "/apps/"+a.Id+"/actions/start", a.GetState() != stateFailed, why)
	}
	return out
}

// StartServices starts, in the background, every service of the cluster that is not running, in
// the order of servicesStartPlan, one after the other, each through its own start (the database
// server's StartDatabaseService, the proxy's StartProxyService, the app's orchestrator start: the
// starts behind database-start, proxy-start and app-start). It returns the plan at once; the
// outcomes are kept as they come (LastServicesRun) and each is logged with who asked (F11).
// ErrServicesBusy: a start is already running on this cluster.
func (cluster *Cluster) StartServices(by string, may func(path string) bool) (ServicesRun, error) {
	run, plan, err := cluster.setUpServicesStart(by, may)
	if err != nil {
		return plan, err
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"Start of the cluster's services asked by %s: %s", by, servicesRunSummary(plan.Services))
	go cluster.runServicesStart(run)
	return plan, nil
}

// setUpServicesStart plans a start under servicesMu, released by defer: a panic of the plan (an
// ACL callback) never leaves the lock taken.
func (cluster *Cluster) setUpServicesStart(by string, may func(path string) bool) (*ServicesRun, ServicesRun, error) {
	cluster.servicesMu.Lock()
	defer cluster.servicesMu.Unlock()
	if cluster.servicesRun != nil && !cluster.servicesRun.Done() {
		return nil, cluster.copyServicesRunLocked(), ErrServicesBusy
	}
	run := &ServicesRun{Action: "start", By: by, Started: time.Now(), Services: cluster.servicesStartPlan(may)}
	cluster.servicesRun = run
	return run, cluster.copyServicesRunLocked(), nil
}

// runServicesStart runs the pending starts of run, one after the other.
func (cluster *Cluster) runServicesStart(run *ServicesRun) {
	defer cluster.endServicesRunOnPanic(run)
	for i := range run.Services {
		cluster.servicesMu.Lock()
		s := run.Services[i]
		if s.Status != "pending" {
			cluster.servicesMu.Unlock()
			continue
		}
		run.Services[i].Status = "starting"
		cluster.servicesMu.Unlock()
		err := cluster.startService(s)
		cluster.servicesMu.Lock()
		if err != nil {
			run.Services[i].Status, run.Services[i].Detail = "failed", err.Error()
		} else {
			run.Services[i].Status = "started"
		}
		cluster.servicesMu.Unlock()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr,
				"Start of the cluster's services asked by %s: %s %s failed: %s", run.By, s.Kind, s.Name, err)
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
				"Start of the cluster's services asked by %s: %s %s started", run.By, s.Kind, s.Name)
		}
	}
	// the hold of a stop on the failover: a start where every database server's start went through
	// asks to lift it, and the monitor lifts it once it sees them all up (checkServicesHold); a
	// master left down with its replicas up would be failed over the moment the hold went
	cluster.servicesMu.Lock()
	databasesUp := true
	for _, s := range run.Services {
		if s.Kind == "database" && s.Status != "started" && s.Status != "running" {
			databasesUp = false
		}
	}
	cluster.servicesMu.Unlock()
	if databasesUp {
		cluster.askServicesHoldLift(run.By)
	} else if cluster.ServicesHeld() != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
			"Start of the cluster's services asked by %s: a database server is not started, the failover stays held", run.By)
	}
	cluster.servicesMu.Lock()
	run.Finished = time.Now()
	summary := servicesRunSummary(run.Services)
	cluster.servicesMu.Unlock()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Start of the cluster's services asked by %s done: %s", run.By, summary)
}

// endServicesRunOnPanic ends a start or a stop whose service call panicked: that service failed
// with the panic, the ones after it never called (a stop's still run, a start's not started), the
// run finished and logged. A panic of one orchestrator call is that service's failure, never the
// process's (F2); a stop's hold stays.
func (cluster *Cluster) endServicesRunOnPanic(run *ServicesRun) {
	r := recover()
	if r == nil {
		return
	}
	cluster.servicesMu.Lock()
	for i := range run.Services {
		switch run.Services[i].Status {
		case "starting", "stopping":
			run.Services[i].Status, run.Services[i].Detail = "failed", fmt.Sprintf("its call panicked: %v", r)
		case "pending":
			if run.Action == "stop" {
				run.Services[i].Status, run.Services[i].Detail = "not_stopped", "still runs: the stop ended at an earlier panic"
			} else {
				run.Services[i].Status, run.Services[i].Detail = "skipped", "not started: the start ended at an earlier panic"
			}
		}
	}
	run.Finished = time.Now()
	cluster.servicesMu.Unlock()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr,
		"The %s of the cluster's services asked by %s ended on a panic: %v", run.Action, run.By, r)
}

// DatabaseDown: the monitor's failure detection holds the server down: Failed, or its checks failing
// past the count at which the detector declares a server failed (failover-falsepositive-ping-counter),
// whatever its state reads. A master whose own replicas are all down can read Master every tick
// while each check of it fails (dev4-tpcc on 2026-12-18, a child cluster's server replicating from
// it: "state transition from Failed changed to: Master" each tick for 7 minutes): its failed
// checks, not its displayed state, say it is down (F5).
func (cluster *Cluster) DatabaseDown(s *ServerMonitor) bool {
	return s.State == stateFailed || s.FailCount >= max(cluster.Conf.MaxFail, 1)
}

// databaseAnswers: the monitor's last check of the server succeeded (its fail count is reset by a
// successful check) and its state is not down.
func databaseAnswers(s *ServerMonitor) bool {
	return !s.IsDown() && s.FailCount == 0
}

// startService starts one service through its own start.
func (cluster *Cluster) startService(s ServiceRun) error {
	switch s.Kind {
	case "database":
		for _, srv := range cluster.GetServers() {
			if srv != nil && srv.URL == s.Name {
				return cluster.StartDatabaseService(srv)
			}
		}
		return fmt.Errorf("server %s is no longer in the cluster", s.Name)
	case "proxy":
		for _, p := range cluster.GetProxies() {
			if p != nil && p.GetURL() == s.Name {
				return cluster.StartProxyService(p)
			}
		}
		return fmt.Errorf("proxy %s is no longer in the cluster", s.Name)
	case "app":
		for _, a := range cluster.GetAppsCopy() {
			if a != nil && a.Name == s.Name {
				err := cluster.Orchestrator().Start(cluster.describeAppIdentity(a), "")
				if errors.Is(err, ErrOrchestratorNotSupported) {
					return fmt.Errorf("the cluster's orchestrator does not start apps: %w", err)
				}
				return err
			}
		}
		return fmt.Errorf("app %s is no longer in the cluster", s.Name)
	}
	return fmt.Errorf("unknown kind of service %q", s.Kind)
}

// LastServicesRun is a copy of the cluster's last start of its services, false when none ran
// since the monitor started.
func (cluster *Cluster) LastServicesRun() (ServicesRun, bool) {
	cluster.servicesMu.Lock()
	defer cluster.servicesMu.Unlock()
	if cluster.servicesRun == nil {
		return ServicesRun{}, false
	}
	return cluster.copyServicesRunLocked(), true
}

func (cluster *Cluster) copyServicesRunLocked() ServicesRun {
	c := *cluster.servicesRun
	c.Services = append([]ServiceRun(nil), cluster.servicesRun.Services...)
	return c
}

// servicesRunSummary counts the services by status, for the log: "3 pending, 1 running".
func servicesRunSummary(services []ServiceRun) string {
	count := map[string]int{}
	var order []string
	for _, s := range services {
		if count[s.Status] == 0 {
			order = append(order, s.Status)
		}
		count[s.Status]++
	}
	var parts []string
	for _, st := range order {
		parts = append(parts, fmt.Sprintf("%d %s", count[st], st))
	}
	if len(parts) == 0 {
		return "no service"
	}
	return strings.Join(parts, ", ")
}
