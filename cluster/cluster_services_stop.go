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

// The stop of a cluster's services (POST /api/clusters/{clusterName}/services/actions/stop, the MCP
// tool cluster-stop), decided by the maintainer on 2026-12-18 with its safeguards: the failover
// held before anything stops, the apps, then the proxies, then the replicas, then the master, no
// replication link touched (T27). Design: doc/implementation/cluster/CLUSTER_SERVICES_START.md.

// ServicesHold is the hold a stop puts on the cluster's failover: the existing gate of
// failover-mode (manual: failure detection elects nobody), set by the stop and saved with the
// cluster's settings (the peers read it through the configuration's sync), inside an intervention
// that names it (WARN0173, kept across a restart: interventions.json). It stays while the services
// are down, the cluster stopped on purpose: each tick sets failover-mode manual again when a
// restart (an /etc value), a reload or a setting set it back (checkServicesHold). A start where
// every database server's start went through asks to lift it, and the monitor lifts it once it
// sees them all up, never on the start's word alone; ending the intervention by hand drops it,
// failover-mode then left manual.
type ServicesHold struct {
	By string    `json:"by"`
	At time.Time `json:"at"`
	// FailoverModeBefore: the failover-mode the hold replaced, given back when it is lifted
	FailoverModeBefore string `json:"failoverModeBefore"`
	// OpenedIntervention: the stop opened the intervention (and the lift ends it); false: it ran
	// already (an operator's), it stays
	OpenedIntervention bool `json:"openedIntervention"`
	// LiftAskedBy, LiftAskedAt: the start that asked to lift the hold; the monitor lifts it at the
	// first tick where it sees every database server up
	LiftAskedBy string    `json:"liftAskedBy,omitempty"`
	LiftAskedAt time.Time `json:"liftAskedAt,omitzero"`
}

// ErrServicesStopRefused: the stop was refused before anything stopped.
var ErrServicesStopRefused = errors.New("the stop of the cluster's services is refused")

// servicesStopPlan lists the services the stop stops, in order: the apps (nothing writes), the
// proxies (no traffic comes), the replicas (no failover candidate is left up), the master last.
// Only a running service is stopped (a failed one is said); a service the caller may not stop
// refuses the whole stop: a cluster half stopped for lack of a right is never what was asked.
func (cluster *Cluster) servicesStopPlan(may func(path string) bool) ([]ServiceRun, []string) {
	out := []ServiceRun{}
	var refused []string
	add := func(kind, name, path string, running bool) {
		s := ServiceRun{Kind: kind, Name: name, Path: path, Status: "pending"}
		if !running {
			s.Status, s.Detail = "skipped", "not running"
		} else if may != nil && !may(path) {
			refused = append(refused, fmt.Sprintf("%s %s (the %s grant)", kind, name,
				map[string]string{"database": config.GrantDBStop, "proxy": config.GrantProxyStop, "app": config.GrantAppStop}[kind]))
		}
		out = append(out, s)
	}
	for _, a := range cluster.GetAppsCopy() {
		if a != nil {
			add("app", a.Name, "/apps/"+a.Id+"/actions/stop", a.GetState() != stateFailed)
		}
	}
	for _, p := range cluster.GetProxies() {
		if p != nil {
			add("proxy", p.GetURL(), "/proxies/"+p.GetId()+"/actions/stop", p.GetState() != stateFailed)
		}
	}
	master := cluster.GetMaster()
	for _, s := range cluster.GetServers() {
		if s != nil && s != master && cluster.ownsServer(s) {
			add("database", s.URL, "/servers/"+s.Id+"/actions/stop", !cluster.DatabaseDown(s))
		}
	}
	if master != nil && cluster.ownsServer(master) {
		add("database", master.URL, "/servers/"+master.Id+"/actions/stop", !cluster.DatabaseDown(master))
	}
	return out, refused
}

// StopServices stops, in the background, the cluster's running services in the order of
// servicesStopPlan, one after the other, each through its own stop (StopDatabaseService,
// StopProxyService, the orchestrator's app stop: the stops behind database-stop, proxy-stop and
// app-stop), after holding the failover (holdServices). A stop that fails ends the run there: the
// services after it are left as they are, the hold stays, and each service's outcome says exactly
// what is stopped. Refused (ErrServicesStopRefused) before anything changes: a failover or a
// switchover running, a running service the caller may not stop; ErrServicesBusy: a start or a
// stop is running.
func (cluster *Cluster) StopServices(by string, may func(path string) bool) (ServicesRun, error) {
	cluster.servicesMu.Lock()
	if cluster.servicesRun != nil && !cluster.servicesRun.Done() {
		running := cluster.copyServicesRunLocked()
		cluster.servicesMu.Unlock()
		return running, ErrServicesBusy
	}
	if cluster.StateMachine != nil && cluster.IsInFailover() {
		cluster.servicesMu.Unlock()
		return ServicesRun{}, fmt.Errorf("%w: a failover or a switchover is running", ErrServicesStopRefused)
	}
	plan, refused := cluster.servicesStopPlan(may)
	if len(refused) > 0 {
		cluster.servicesMu.Unlock()
		return ServicesRun{}, fmt.Errorf("%w: you may not stop %s", ErrServicesStopRefused, strings.Join(refused, ", "))
	}
	if err := cluster.holdServices(by); err != nil {
		cluster.servicesMu.Unlock()
		return ServicesRun{}, fmt.Errorf("%w: the failover could not be held: %v", ErrServicesStopRefused, err)
	}
	run := &ServicesRun{Action: "stop", By: by, Started: time.Now(), Services: plan}
	cluster.servicesRun = run
	copied := cluster.copyServicesRunLocked()
	cluster.servicesMu.Unlock()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"Stop of the cluster's services asked by %s, its failover held: %s", by, servicesRunSummary(copied.Services))
	go cluster.runServicesStop(run)
	return copied, nil
}

// runServicesStop runs the stops of run, one after the other, until one fails.
func (cluster *Cluster) runServicesStop(run *ServicesRun) {
	var stopErr error
	for i := range run.Services {
		cluster.servicesMu.Lock()
		s := run.Services[i]
		if s.Status != "pending" {
			cluster.servicesMu.Unlock()
			continue
		}
		if stopErr != nil {
			run.Services[i].Status, run.Services[i].Detail = "running", "not stopped: the stop ended at an earlier failure"
			cluster.servicesMu.Unlock()
			continue
		}
		run.Services[i].Status = "stopping"
		cluster.servicesMu.Unlock()
		err := cluster.stopService(s)
		cluster.servicesMu.Lock()
		if err != nil {
			run.Services[i].Status, run.Services[i].Detail = "failed", err.Error()
			stopErr = err
		} else {
			run.Services[i].Status = "stopped"
		}
		cluster.servicesMu.Unlock()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr,
				"Stop of the cluster's services asked by %s: %s %s failed: %s; the stop ends here, the failover stays held", run.By, s.Kind, s.Name, err)
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
				"Stop of the cluster's services asked by %s: %s %s stopped", run.By, s.Kind, s.Name)
		}
	}
	cluster.servicesMu.Lock()
	run.Finished = time.Now()
	summary := servicesRunSummary(run.Services)
	cluster.servicesMu.Unlock()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"Stop of the cluster's services asked by %s done: %s; the failover stays held until a start", run.By, summary)
}

// stopService stops one service through its own stop.
func (cluster *Cluster) stopService(s ServiceRun) error {
	switch s.Kind {
	case "database":
		for _, srv := range cluster.GetServers() {
			if srv != nil && srv.URL == s.Name {
				return cluster.StopDatabaseService(srv)
			}
		}
		return fmt.Errorf("server %s is no longer in the cluster", s.Name)
	case "proxy":
		for _, p := range cluster.GetProxies() {
			if p != nil && p.GetURL() == s.Name {
				return cluster.StopProxyService(p)
			}
		}
		return fmt.Errorf("proxy %s is no longer in the cluster", s.Name)
	case "app":
		for _, a := range cluster.GetAppsCopy() {
			if a != nil && a.Name == s.Name {
				err := cluster.Orchestrator().StopAppService(a, "")
				if errors.Is(err, ErrOrchestratorNotSupported) {
					return fmt.Errorf("the cluster's orchestrator does not stop apps: %w", err)
				}
				return err
			}
		}
		return fmt.Errorf("app %s is no longer in the cluster", s.Name)
	}
	return fmt.Errorf("unknown kind of service %q", s.Kind)
}

// holdServices holds the cluster's failover for a stop: failover-mode manual (the existing gate of
// failure detection, saved and synced to the peers), inside an intervention naming the stop and
// who asked (opened for it, or the one running), the mode before kept to give it back.
func (cluster *Cluster) holdServices(by string) error {
	if cluster.Conf == nil {
		return errors.New("no configuration")
	}
	interventionMu.Lock()
	if cur := cluster.InterventionCurrent; cluster.IsIntervention && cur != nil && cur.ServicesHold != nil {
		// held already (a stop after a stop that ended half-way, or after a start the monitor has
		// not seen through yet): a lift asked is withdrawn
		cur.ServicesHold.LiftAskedBy, cur.ServicesHold.LiftAskedAt = "", time.Time{}
		cluster.SaveInterventionHistory()
		interventionMu.Unlock()
		return nil
	}
	interventionMu.Unlock()
	hold := &ServicesHold{By: by, At: time.Now(), FailoverModeBefore: cluster.Conf.FailMode}
	if !cluster.IsIntervention {
		reason := fmt.Sprintf("cluster services stopped by %s: failover held (failover-mode manual) until a start", by)
		if err := cluster.StartIntervention(by, reason, "cluster"); err != nil {
			return err
		}
		hold.OpenedIntervention = true
	}
	interventionMu.Lock()
	if cluster.InterventionCurrent != nil {
		cluster.InterventionCurrent.ServicesHold = hold
	}
	cluster.SaveInterventionHistory()
	interventionMu.Unlock()
	if !cluster.Conf.Interactive {
		cluster.SetInteractive(true)
		cluster.Save()
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"Failover held by %s for the stop of the cluster's services (failover-mode was %q)", by, hold.FailoverModeBefore)
	return nil
}

// askServicesHoldLift records that a start asks to lift the stop's hold; the monitor lifts it once
// it sees every database server up (checkServicesHold). No hold: nothing done.
func (cluster *Cluster) askServicesHoldLift(by string) {
	interventionMu.Lock()
	cur := cluster.InterventionCurrent
	asked := cluster.IsIntervention && cur != nil && cur.ServicesHold != nil
	if asked {
		cur.ServicesHold.LiftAskedBy, cur.ServicesHold.LiftAskedAt = by, time.Now()
		cluster.SaveInterventionHistory()
	}
	interventionMu.Unlock()
	if asked {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
			"Start of the cluster's services asked by %s: the failover hold is lifted once the monitor sees every database server up", by)
	}
}

// servicesSeenUp: the monitor's last check of the master, and of every other database server of the
// cluster's own, succeeded (databaseAnswers). Never the displayed state alone: a stopped master
// can read Master while its replicas are down (DatabaseDown), and lifting on that view let the
// failover elect a replica the moment the master read Failed (dev4-tpcc, 2026-12-18).
func (cluster *Cluster) servicesSeenUp() bool {
	master := cluster.GetMaster()
	if master == nil || !databaseAnswers(master) {
		return false
	}
	for _, s := range cluster.GetServers() {
		if s != nil && cluster.ownsServer(s) && !databaseAnswers(s) {
			return false
		}
	}
	return true
}

// releaseServicesHold lifts a stop's hold, the start that asked it seen through by the monitor:
// failover-mode given back as it was, the intervention ended when the stop opened it. Nothing to
// lift: nothing done.
func (cluster *Cluster) releaseServicesHold(by string) {
	interventionMu.Lock()
	cur := cluster.InterventionCurrent
	var hold *ServicesHold
	if cluster.IsIntervention && cur != nil {
		hold = cur.ServicesHold
		cur.ServicesHold = nil
	}
	interventionMu.Unlock()
	if hold == nil {
		return
	}
	if hold.FailoverModeBefore != "manual" && cluster.Conf.Interactive {
		cluster.SetInteractive(false)
		cluster.Save()
	}
	if hold.OpenedIntervention {
		if err := cluster.EndIntervention(by); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Failover hold lifted, the intervention not ended: %s", err)
		}
	} else {
		interventionMu.Lock()
		cluster.SaveInterventionHistory()
		interventionMu.Unlock()
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"Failover hold of the stop by %s lifted: the start of %s done and every database server seen up (failover-mode %q)", hold.By, by, cluster.Conf.FailMode)
}

// checkServicesHold keeps or lifts a stop's hold, once a tick, after the topology's refresh and
// before the failure check. A start asked the lift and the monitor sees every database server up:
// lifted. Else failover-mode back to automatic while the services are stopped on purpose (a restart
// reading an /etc value, a reload, a setting) is set manual again, said. Ending the intervention
// drops the hold.
func (cluster *Cluster) checkServicesHold() {
	hold := cluster.ServicesHeld()
	if hold == nil {
		return
	}
	if hold.LiftAskedBy != "" && cluster.servicesSeenUp() {
		cluster.releaseServicesHold(hold.LiftAskedBy)
		return
	}
	if cluster.Conf.Interactive {
		return
	}
	cluster.SetInteractive(true)
	cluster.Save()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
		"failover-mode was set back to automatic while the services stopped by %s are held: manual again until a start of the services (or end the intervention to drop the hold)", hold.By)
}

// ServicesHeld is the hold of a stop on the cluster's failover, nil when there is none.
func (cluster *Cluster) ServicesHeld() *ServicesHold {
	interventionMu.Lock()
	defer interventionMu.Unlock()
	if !cluster.IsIntervention || cluster.InterventionCurrent == nil || cluster.InterventionCurrent.ServicesHold == nil {
		return nil
	}
	h := *cluster.InterventionCurrent.ServicesHold
	return &h
}
