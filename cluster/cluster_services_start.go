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

// ErrServicesStartRunning: a start of the cluster's services is already running.
var ErrServicesStartRunning = errors.New("a start of the cluster's services is already running")

// ServicesStart is a start of the cluster's services: who asked, when, and each service's outcome.
// The cluster keeps the last one (LastServicesStart).
type ServicesStart struct {
	By       string         `json:"by"`
	Started  time.Time      `json:"started"`
	Finished time.Time      `json:"finished,omitzero"`
	Services []ServiceStart `json:"services"`
}

// ServiceStart is one service of a start and its outcome. Status: pending (waits its turn),
// starting, started (its start returned without error: the monitor sees it come up), failed (the
// start returned an error: Detail), skipped (not started: Detail says why), running (it already
// runs, nothing to do).
type ServiceStart struct {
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
func (s ServicesStart) Done() bool { return !s.Finished.IsZero() }

// servicesStartPlan lists the cluster's services in their start order, each pending, running or
// skipped. Only a failed service is started: a suspect one, or one whose login fails, may run
// (and an orchestrated start restarts a running service). The order: the database servers first (the master as last known, else the preferred masters,
// before the others: the cluster comes back on its master, never an election among replicas
// started first), then the proxies (their backends up), then the apps (their databases and
// proxies up). may tells whether the caller may start a service (the right of its own start,
// Path); a service it may not is skipped.
func (cluster *Cluster) servicesStartPlan(may func(path string) bool) []ServiceStart {
	out := []ServiceStart{}
	add := func(kind, name, path string, running bool, why string) {
		s := ServiceStart{Kind: kind, Name: name, Path: path, Status: "pending"}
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
			if s == nil || first[s.URL] != pass {
				continue
			}
			why := ""
			if s.IsMaintenance {
				why = "in maintenance: take it out of maintenance, or start it alone"
			}
			add("database", s.URL, "/servers/"+s.Id+"/actions/start", s.State != stateFailed, why)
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
// outcomes are kept as they come (LastServicesStart) and each is logged with who asked (F11).
// ErrServicesStartRunning: a start is already running on this cluster.
func (cluster *Cluster) StartServices(by string, may func(path string) bool) (ServicesStart, error) {
	cluster.servicesStartMu.Lock()
	if cluster.servicesStart != nil && !cluster.servicesStart.Done() {
		running := cluster.copyServicesStartLocked()
		cluster.servicesStartMu.Unlock()
		return running, ErrServicesStartRunning
	}
	run := &ServicesStart{By: by, Started: time.Now(), Services: cluster.servicesStartPlan(may)}
	cluster.servicesStart = run
	plan := cluster.copyServicesStartLocked()
	cluster.servicesStartMu.Unlock()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"Start of the cluster's services asked by %s: %s", by, servicesStartSummary(plan.Services))
	go cluster.runServicesStart(run)
	return plan, nil
}

// runServicesStart runs the pending starts of run, one after the other.
func (cluster *Cluster) runServicesStart(run *ServicesStart) {
	for i := range run.Services {
		cluster.servicesStartMu.Lock()
		s := run.Services[i]
		if s.Status != "pending" {
			cluster.servicesStartMu.Unlock()
			continue
		}
		run.Services[i].Status = "starting"
		cluster.servicesStartMu.Unlock()
		err := cluster.startService(s)
		cluster.servicesStartMu.Lock()
		if err != nil {
			run.Services[i].Status, run.Services[i].Detail = "failed", err.Error()
		} else {
			run.Services[i].Status = "started"
		}
		cluster.servicesStartMu.Unlock()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr,
				"Start of the cluster's services asked by %s: %s %s failed: %s", run.By, s.Kind, s.Name, err)
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
				"Start of the cluster's services asked by %s: %s %s started", run.By, s.Kind, s.Name)
		}
	}
	cluster.servicesStartMu.Lock()
	run.Finished = time.Now()
	summary := servicesStartSummary(run.Services)
	cluster.servicesStartMu.Unlock()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Start of the cluster's services asked by %s done: %s", run.By, summary)
}

// startService starts one service through its own start.
func (cluster *Cluster) startService(s ServiceStart) error {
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
				err := cluster.Orchestrator().StartAppService(a, "")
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

// LastServicesStart is a copy of the cluster's last start of its services, false when none ran
// since the monitor started.
func (cluster *Cluster) LastServicesStart() (ServicesStart, bool) {
	cluster.servicesStartMu.Lock()
	defer cluster.servicesStartMu.Unlock()
	if cluster.servicesStart == nil {
		return ServicesStart{}, false
	}
	return cluster.copyServicesStartLocked(), true
}

func (cluster *Cluster) copyServicesStartLocked() ServicesStart {
	c := *cluster.servicesStart
	c.Services = append([]ServiceStart(nil), cluster.servicesStart.Services...)
	return c
}

// servicesStartSummary counts the services by status, for the log: "3 pending, 1 running".
func servicesStartSummary(services []ServiceStart) string {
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
