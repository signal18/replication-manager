// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/share"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/state"
	ini "gopkg.in/ini.v1"
)

// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

func (cluster *Cluster) OpenSVCUnprovisionAppService(app *App) error {
	if err := cluster.refuseMonitorOnlyApp(app); err != nil {
		return err
	}
	svc := cluster.OpenSVCConnect()
	var opErr error
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		node, err := cluster.OpenSVCFoundAppAgent(app)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can't find app agent %s, %s", app.GetId(), err)
			opErr = errors.Join(opErr, err)
		} else {
			for _, service := range node.Svc {
				if app.GetServiceName() == service.Svc_name {
					idaction, err := svc.UnprovisionService(node.Node_id, service.Svc_id)
					if err != nil {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can't queue unprovision app %s, %s", app.GetId(), err)
						opErr = errors.Join(opErr, err)
						continue
					}

					err = cluster.OpenSVCWaitDequeue(svc, idaction)
					if err != nil {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can't unprovision app %s, %s", app.GetId(), err)
						opErr = errors.Join(opErr, err)
					}
				}
			}
		}
	} else if svc.IsV3() {
		err := cluster.openSVCActionWhenIdleV3(svc, app.GetServiceName(), func() error { return svc.PurgeServiceV3(cluster.Name, app.GetServiceName()) })
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not unprovision app service:  %s ", err)
			opErr = errors.Join(opErr, err)
		}
		for _, volumename := range app.GetVolumes(true) {
			if verr := config.ValidateVolumeName(volumename); verr != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Not unprovisioning app volume: %s", verr)
				opErr = errors.Join(opErr, verr)
				continue
			}
			err = svc.PurgeServiceV3(cluster.Name, cluster.Name+"/vol/"+volumename)
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not unprovision app volume:  %s ", err)
				opErr = errors.Join(opErr, err)
			}
		}
	} else {
		err := svc.PurgeServiceV2(cluster.GetName(), app.GetServiceName(), app.GetAgent())
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not unprovision app service:  %s ", err)
			opErr = errors.Join(opErr, err)
		}
		for _, volumename := range app.GetVolumes(true) {
			if verr := config.ValidateVolumeName(volumename); verr != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Not unprovisioning app volume: %s", verr)
				opErr = errors.Join(opErr, verr)
				continue
			}
			err = svc.PurgeServiceV2(cluster.Name, cluster.Name+"/vol/"+volumename, app.GetAgent())
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not unprovision app volume:  %s ", err)
				opErr = errors.Join(opErr, err)
			}
		}
	}

	return opErr
}

func (cluster *Cluster) OpenSVCStopAppService(app *App, node string) error {
	if err := cluster.refuseMonitorOnlyApp(app); err != nil {
		return err
	}
	svc := cluster.OpenSVCConnect()
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		service, err := svc.GetServiceFromName(cluster.Name + "/svc/" + app.GetName())
		if err != nil {
			return err
		}

		if node != "" {
			agents, err := cluster.FoundAllAppAgents(app)
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not find app agents:  %s ", err)
				return err
			}
			for _, agent := range agents {
				if strings.ToUpper(node) == "ALL" || strings.EqualFold(node, agent.Node_name) {
					_, err := svc.StopService(agent.Node_id, service.Svc_id)
					if err != nil {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not stop app in %s:  %s ", agent.Node_name, err)
						return err
					}
				}
			}
		} else {
			agent, err := cluster.OpenSVCFoundAppAgent(app)
			if err != nil {
				return err
			}
			svc.StopService(agent.Node_id, service.Svc_id)
		}
	} else if svc.IsV3() {
		if !AppRestartAllNodes(node) {
			// a node given: that instance only, like the restart (#2223), frozen first so the
			// orchestrator does not start it again or move it while it is stopped; its start
			// on the node unfreezes it
			if err := svc.FreezeInstanceV3(node, app.GetServiceName()); err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "Can not freeze app %s on %s: %s (stopping it unfrozen)", app.Name, node, err)
			}
			if err := svc.StopInstanceV3(node, app.GetServiceName()); err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not stop app %s on %s: %s", app.Name, node, err)
				return err
			}
			return nil
		}
		err := svc.StopServiceV3(cluster.Name, app.GetServiceName())
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not stop app:  %s ", err)
			return err
		}
	} else {
		if strings.ToUpper(node) == "ALL" {
			err := svc.StopServiceV2(cluster.Name, app.GetServiceName(), "*")
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not stop app:  %s ", err)
				return err
			}
		} else {
			agentName := app.GetAgent()
			if node != "" {
				agentName = node
			}
			err := svc.StopServiceV2(cluster.Name, app.GetServiceName(), agentName)
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not stop app:  %s ", err)
				return err
			}
		}
	}
	return nil
}

func (cluster *Cluster) OpenSVCStartAppService(app *App, node string) error {
	if err := cluster.refuseMonitorOnlyApp(app); err != nil {
		return err
	}
	svc := cluster.OpenSVCConnect()
	if svc.IsV3() && !AppRestartAllNodes(node) {
		// a node given: that instance only, then unfrozen (its stop on the node froze it)
		if err := startWhenStopped(func() error { return svc.StartInstanceV3(node, app.GetServiceName()) }, appStartStoppingTimeout, appStartStoppingPause); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not start app %s on %s: %s", app.Name, node, err)
			return err
		}
		if err := svc.UnfreezeInstanceV3(node, app.GetServiceName()); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "Can not unfreeze app %s on %s: %s", app.Name, node, err)
		}
		app.ArmOpenSVCPGCap()
		return nil
	}
	if svc.IsV3() {
		err := startWhenStopped(func() error { return cluster.openSVCStartOrRecoverV3(svc, app.GetServiceName()) }, appStartStoppingTimeout, appStartStoppingPause)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not start app:  %s ", err)
			return err
		}
		app.ArmOpenSVCPGCap()
		return nil
	}
	agent := app.GetAgent()
	if strings.ToUpper(node) == "ALL" {
		nodes := strings.Split(app.GetAppConfig().ProvAppAgents, ",")
		for _, n := range nodes {
			err := svc.StartServiceV2(cluster.Name, app.GetServiceName(), n)
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not start app:  %s ", err)
				return err
			}
		}
	} else {
		if node != "" {
			agent = node
		}
		err := svc.StartServiceV2(cluster.Name, app.GetServiceName(), agent)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not start app:  %s ", err)
			return err
		}
		return nil
	}
	return nil
}

// appStartStoppingTimeout bounds how long an app start is sent again while the orchestrator
// answers that the instance is still stopping; appStartStoppingPause is the pause between two
// sends (variables for the tests).
var (
	appStartStoppingTimeout = 3 * time.Minute
	appStartStoppingPause   = 5 * time.Second
)

// startWhenStopped sends a start and, while the orchestrator refuses it because the instance is
// still in its stop (408 "<svc> is stopping on <node>: the instance monitor reads the request
// when the action ends, and may refuse it then"), sends it again every pause until it is
// accepted or the deadline passes. The restart's stop step waits on the orchestrator's stopped
// state first; this covers a start sent by hand, or one that races a stop asked elsewhere. Any
// other answer is returned as is.
func startWhenStopped(start func() error, deadline, pause time.Duration) error {
	until := time.Now().Add(deadline)
	for {
		err := start()
		if err == nil || !isStopStillRunning(err) || time.Now().After(until) {
			return err
		}
		time.Sleep(pause)
	}
}

// openSVCInstancesStopped judges the daemon's instances of an app (the one on node, every one
// when node is "", ALL or *): stopped when none is available (avail up, warn or stdby up) and
// none is in an action (a monitor state ending in "ing": stopping, shutting, starting...). An
// instance whose stop failed is not stopped: the wait reports it at its deadline. No instance
// (none on that node) is stopped. detail lists what was read.
func openSVCInstancesStopped(states []opensvc.InstanceStateV3, node string) (bool, string, error) {
	all := AppRestartAllNodes(node)
	stopped := true
	parts := []string{}
	for _, st := range states {
		if !all && !strings.EqualFold(st.Node, node) {
			continue
		}
		avail, mon := st.Avail, st.MonitorState
		parts = append(parts, fmt.Sprintf("%s avail %q monitor %q", st.Node, avail, mon))
		switch {
		case strings.HasSuffix(mon, "ing"), strings.HasSuffix(mon, "failed"):
			stopped = false
		case avail == "up", avail == "warn", avail == "stdby up":
			stopped = false
		}
	}
	if len(parts) == 0 {
		return true, "no instance", nil
	}
	return stopped, strings.Join(parts, ", "), nil
}

// openSVCStartOrRecoverV3 starts a service by orchestration and, when the orchestrator
// refuses because the failover object sits in warn state (an instance whose last start
// failed: 409 "failover object is warn state") or because an orchestration is already in
// progress (a restart the daemon keeps retrying), recovers the way OpenSVC advises: abort
// (clears the warn and the pending orchestration) then restart (atomic). A start from the
// GUI on pg1.curepipe was refused for hours after a 5 s pause-container timeout at boot
// (2026-10-08); clear alone does not lift the warn.
func (cluster *Cluster) openSVCStartOrRecoverV3(svc opensvc.Collector, service string) error {
	err := svc.StartServiceV3(cluster.Name, service)
	if err == nil || !(isWarnObjectRefusal(err) || isOrchestrationInProgress(err)) {
		return err
	}
	// A warn-state object, or an orchestration the daemon keeps retrying on a start that
	// fails every time (a "restarted" global expect stuck on a 5 s pause timeout kept
	// mattermost2 and erpnext-backend refusing every action, 2026-10-08): abort it, then
	// restart once the abort has settled.
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Start of %s refused (%s): abort then restart", service, strings.TrimSpace(err.Error()))
	if abortErr := svc.AbortServiceV3(cluster.Name, service); abortErr != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "Abort of %s before restart failed: %s (proceeding)", service, abortErr)
	}
	if restartErr := cluster.openSVCRestartWhenIdleV3(svc, service); restartErr != nil {
		return fmt.Errorf("start refused (%w), restart after abort failed: %w", err, restartErr)
	}
	return nil
}

// openSVCRestartWhenIdleV3 restarts a service by orchestration, retrying while the
// orchestrator answers that another orchestration (the abort just sent) is still in
// progress: the abort is asynchronous, a restart sent right behind it is refused with
// 409 "orchestration ... already in progress" (pg1.curepipe, 2026-10-08).
func (cluster *Cluster) openSVCRestartWhenIdleV3(svc opensvc.Collector, service string) error {
	var err error
	deadline := time.Now().Add(orchestrationSettleTimeout)
	for {
		err = svc.RestartServiceV3(cluster.Name, service)
		if err == nil || !isOrchestrationInProgress(err) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(2 * time.Second)
	}
}

// openSVCActionWhenIdleV3 runs an object action (purge, create) and, when the orchestrator
// answers that an orchestration is already in progress (a restart the daemon keeps
// retrying), aborts it and retries the action until it settles (orchestrationSettleTimeout).
// erpnext-frontend could be neither unprovisioned nor provisioned behind a stuck restart
// (2026-10-08).
func (cluster *Cluster) openSVCActionWhenIdleV3(svc opensvc.Collector, service string, action func() error) error {
	return retryWhenIdle(func() error { return svc.AbortServiceV3(cluster.Name, service) }, action, orchestrationSettleTimeout)
}

// retryWhenIdle: run the action; on "already in progress" abort once, then retry every 2 s
// until the action is accepted or the deadline passes. Any other error is returned as is.
func retryWhenIdle(abort func() error, action func() error, settle time.Duration) error {
	err := action()
	if err == nil || !isOrchestrationInProgress(err) {
		return err
	}
	_ = abort()
	deadline := time.Now().Add(settle)
	for {
		time.Sleep(2 * time.Second)
		err = action()
		if err == nil || !isOrchestrationInProgress(err) || time.Now().After(deadline) {
			return err
		}
	}
}

// orchestrationSettleTimeout bounds the wait for a previous orchestration to end.
const orchestrationSettleTimeout = 45 * time.Second

// isOrchestrationInProgress: the orchestrator's 409 while a previous orchestration runs.
func isOrchestrationInProgress(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "already in progress")
}

// isWarnObjectRefusal: the orchestrator's 409 on a start of an object in warn state.
func isWarnObjectRefusal(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "warn state")
}

// OpenSVCUpdateAppTemplate regenerates the service definition of an app and pushes it to
// OpenSVC in place (UpdateObjectV3), as OpenSVCUpdateDatabaseTemplate does for a database
// server before a rolling restart: a changed mount, environment or container reaches the
// live object without a reprovisioning, the next restart runs the new definition. Returns
// once the node has loaded it (#1792).
func (cluster *Cluster) OpenSVCUpdateAppTemplate(app *App) error {
	// a monitor-only app's service is not ours: replacing its definition with our template
	// would break it (it was written by hand, with containers our template does not have)
	if err := cluster.refuseMonitorOnlyApp(app); err != nil {
		return err
	}
	svc := cluster.OpenSVCConnect()
	if !svc.IsV3() {
		return fmt.Errorf("the service definition update requires the OpenSVC v3 API")
	}
	// the refreshed definition carries the sensor sidecar, whose keys only the
	// provisioning published: lapasse/phpmyadmin (sagacita, 2026-10-09) got a sidecar
	// without SENSOR_API_KEY nor its APP_JOB_SCRIPT key and the instance ended warn (#1944)
	cluster.openSVCEnsureSensorPrerequisitesLogged(svc, app.ServiceName)
	res, err := cluster.OpenSVCGetAppTemplateV3(app)
	if err != nil {
		return err
	}
	svcparts := strings.SplitN(app.ServiceName, "/", 3)
	if len(svcparts) != 3 {
		return fmt.Errorf("invalid service name format %q, expected namespace/kind/name", app.ServiceName)
	}
	ns, kind, svcname := svcparts[0], svcparts[1], svcparts[2]
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Refreshing OpenSVC template for %s", app.ServiceName)
	if _, err = svc.UpdateObjectV3(ns, kind, svcname, res); err != nil {
		return err
	}
	app.TemplateMD5 = misc.GetMD5HashFromBytes(res)
	if err := svc.WaitObjectConfigSettledV3(app.Agent, ns, kind, svcname, openSVCConfigSettleTimeout); err != nil {
		return err
	}
	// its volume objects follow the sizes it declares (prov_opensvc_volume_push.go)
	cluster.openSVCGrowDefinitionVolumes(svc, app.ServiceName, app.Agent, res, app.Name, app.GetId(), false)
	return nil
}

// AppRestartAllNodes: no node, ALL or * restarts every instance.
func AppRestartAllNodes(node string) bool {
	return node == "" || strings.ToUpper(node) == "ALL" || node == "*"
}

// OpenSVCRestartAppService restarts an app: on OpenSVC v3, the instance on node when one is
// given (#2223), else every instance, which the orchestrator restarts one at a time.
func (cluster *Cluster) OpenSVCRestartAppService(app *App, node string, rid string) error {
	if err := cluster.refuseMonitorOnlyApp(app); err != nil {
		return err
	}
	if err := ValidateAppRestartRid(rid); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "App restart validation failed: %s", err)
		return err
	}

	svc := cluster.OpenSVCConnect()
	if svc.IsV3() {
		// like the database rolling restart: the definition first, then the restart
		if err := cluster.OpenSVCUpdateAppTemplate(app); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "App %s restarts on its current definition, the refresh failed: %s", app.Name, err)
		}
		if rid != "" {
			scope := "every instance"
			if !AppRestartAllNodes(node) {
				scope = "the instance on " + node
			}
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "RID restart is not supported in OpenSVC v3, restarting %s of app %s", scope, app.Name)
		}
		if !AppRestartAllNodes(node) {
			// a node given: that instance only (#2223)
			if err := svc.RestartInstanceV3(node, app.GetServiceName()); err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not restart app %s on %s: %s", app.Name, node, err)
				return err
			}
			app.ArmOpenSVCPGCap()
			return nil
		}
		// every instance: the orchestrator restarts them one at a time, each after the
		// prior instance is back up
		err := svc.RestartServiceV3(cluster.Name, app.GetServiceName())
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not restart app:  %s ", err)
			return err
		}
		app.ArmOpenSVCPGCap()
		return nil
	}
	agent := app.GetAgent()
	// not AppRestartAllNodes: on v2 no node means the default agent, not every node
	if strings.ToUpper(node) == "ALL" || node == "*" {
		err := svc.RestartServiceV2(cluster.Name, app.GetServiceName(), "*", rid)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not restart app:  %s ", err)
			return err
		}
	} else {
		if node != "" {
			agent = node
		}
		err := svc.RestartServiceV2(cluster.Name, app.GetServiceName(), agent, rid)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not restart app:  %s ", err)
			return err
		}
		return nil
	}
	return nil
}

func (cluster *Cluster) OpenSVCAbortAppService(app *App) error {
	if err := cluster.refuseMonitorOnlyApp(app); err != nil {
		return err
	}
	svc := cluster.OpenSVCConnect()
	if cluster.Conf.ProvOpensvcUseCollectorAPI || !svc.IsV3() {
		err := ErrOpenSVCAbortNotSupported
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not abort app: %s", err)
		return err
	}

	err := svc.AbortServiceV3(cluster.Name, app.GetServiceName())
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not abort app: %s", err)
		return err
	}

	return nil
}

func (cluster *Cluster) OpenSVCClearAppInstanceState(app *App, node string) error {
	if err := cluster.refuseMonitorOnlyApp(app); err != nil {
		return err
	}
	svc := cluster.OpenSVCConnect()
	if cluster.Conf.ProvOpensvcUseCollectorAPI || !svc.IsV3() {
		err := ErrOpenSVCClearNotSupported
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not clear app instance state: %s", err)
		return err
	}

	agent := app.GetAgent()
	if node != "" {
		agent = node
	}

	err := svc.ClearInstanceV3(agent, app.GetServiceName())
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not clear app instance state: %s", err)
		return err
	}

	return nil
}

// validateAppVolumeSizes checks that every non-blank volume Size in the app's
// deployment is a valid size string.  It validates without mutating or logging
// so it is safe to call from any provision entrypoint.  Returns the first
// invalid entry as an error that names the app, volume, and raw size.
func validateAppVolumeSizes(app *App) error {
	if app.AppConfig == nil || app.AppConfig.Deployment == nil {
		return nil
	}
	appcnf := app.AppConfig
	for _, vol := range appcnf.Deployment.Storages.Volumes {
		if vol.Size == "" {
			continue
		}
		if _, err := config.NormalizeVolumeSize(vol.Size); err != nil {
			return fmt.Errorf("app %q volume %q has invalid persisted size %q: fix the TOML and reload before provisioning", appcnf.AppHost, vol.Name, vol.Size)
		}
	}
	return nil
}

func (cluster *Cluster) OpenSVCProvisionAppV3(app *App, svc opensvc.Collector, agent opensvc.Host) error {
	if err := validateAppVolumeSizes(app); err != nil {
		return err
	}

	// a database engine app that is a monitored server brings the cluster its credential
	cluster.adoptEngineAppCredential(app)
	err := cluster.OpenSVCCreateAppVariableMaps(agent.Node_name, app)
	if err != nil {
		return err
	}
	cluster.openSVCEnsureAppNamespaceEnv(svc, agent.Node_name)
	if err := cluster.openSVCEnsureSensorPrerequisites(svc); err != nil {
		// The sidecar is monitoring, never a reason to refuse the app: log and go on, a
		// later provision publishes what is missing.
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "App %s sensor prerequisites not published: %s", app.Name, err)
	}

	res, err := cluster.OpenSVCGetAppTemplateV3(app)
	if err != nil {
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "%s", templateForLog(string(res)))

	templatefile := filepath.Join(app.Datadir, "opensvc_template.ini")
	if err := os.WriteFile(templatefile, res, 0600); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "Failed to write template file %s: %s", templatefile, err)
	}

	app.TemplateMD5Prov = misc.GetMD5HashFromBytes(res)
	app.TemplateMD5 = app.TemplateMD5Prov

	var body []byte
	err = cluster.openSVCActionWhenIdleV3(svc, app.ServiceName, func() error {
		var cerr error
		body, cerr = svc.CreateTemplateV3(cluster.Name, app.ServiceName, app.Agent, res)
		return cerr
	})
	if err != nil {
		if !isOpenSVCAlreadyExists(err) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not provision app:  %s ", err)
			return err
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "App template already exists, reusing existing template: %s", app.ServiceName)
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Template created with response: %s", body)
	}

	delay := normalizeOpenSVCV3ProvisionDelay(cluster.Conf.ProvOpensvcV3ProvisionDelay)
	time.Sleep(time.Duration(delay) * time.Second)

	return svc.ProvisionServiceV3(cluster.Name, app.ServiceName)
}

func (cluster *Cluster) OpenSVCProvisionAppService(app *App) error {
	svc := cluster.OpenSVCConnect()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlDbg, "Provisioning app %s on OpenSVC", app.GetId())
	agent, err := cluster.OpenSVCFoundAppAgent(app)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not find app agent:  %s ", err)
		cluster.errorChan <- err
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlDbg, "Found app agent %s. Creating maps", agent.Node_name)

	// Database auto-create (#1870): the schema and the user exist before the service runs;
	// a refusal (foreign schema or user) aborts the provision.
	if err := cluster.ProvisionAppDatabase(app); err != nil {
		cluster.errorChan <- err
		return err
	}
	// API token (#2158): renewed before the variables are pushed when close to expiry; a
	// failure keeps the current token (still valid) and the provision goes on.
	if _, err := cluster.RenewAppAPIToken(app); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn, "App %s: API token not renewed: %s", app.Name, err)
	}

	if !cluster.Conf.ProvOpensvcUseCollectorAPI && svc.IsV3() {
		err = cluster.OpenSVCProvisionAppV3(app, svc, agent)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not provision app:  %s ", err)
			cluster.errorChan <- err
			return err
		}
		if err = cluster.OpenSVCProvisionRoute(app); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr,
				"App %s service provisioned but route publication failed: %s — retry via update-routes when DNS and gateway are ready", app.GetId(), err)
		}
		// om3 applies the pg keywords on a pg update only: armed here like after a start,
		// or a new app runs uncapped until its first restart
		app.ArmOpenSVCPGCap()
		cluster.errorChan <- nil
		return nil
	}

	if err := validateAppVolumeSizes(app); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not provision app: %s", err)
		cluster.errorChan <- err
		return err
	}

	err = cluster.OpenSVCCreateAppVariableMaps(agent.Node_name, app)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not create maps:  %s ", err)
		cluster.errorChan <- err
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlDbg, "Getting app template %s for OpenSVC", app.GetId())

	res, err := cluster.OpenSVCGetAppTemplateV2(app)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not get app template:  %s ", err)
		cluster.errorChan <- err
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlDbg, "Creating app template %s on OpenSVC", app.GetId())

	templatefile := filepath.Join(app.Datadir, "opensvc_template.json")
	_ = os.WriteFile(templatefile, res, 0644)

	app.TemplateMD5Prov = misc.GetMD5HashFromBytes(res)
	app.TemplateMD5 = app.TemplateMD5Prov

	err = svc.CreateTemplateV2(cluster.Name, app.ServiceName, app.Agent, res)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not create app template:  %s ", err)
		cluster.errorChan <- err
		return err
	}
	if err = cluster.OpenSVCProvisionRoute(app); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr,
			"App %s service provisioned but route publication failed: %s — retry via update-routes when DNS and gateway are ready", app.GetId(), err)
	}
	app.ArmOpenSVCPGCap()
	cluster.errorChan <- nil
	return nil
}

// OpenSVCGetAppTemplateSectionMap renders the app's service definition. A refusal is kept
// on the app (APPERR012, an ERROR state in the app's view) until a rendering succeeds: the
// provisioning and the definition refresh stop on it, the running containers stay.
func (cluster *Cluster) OpenSVCGetAppTemplateSectionMap(app *App) (map[string]map[string]string, error) {
	svcsection, err := cluster.openSVCAppTemplateSectionMap(app)
	if err != nil {
		app.setServiceDefinitionError(err.Error())
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlErr, "App %s: service definition refused: %s", app.Name, err)
		return nil, err
	}
	app.setServiceDefinitionError("")
	return svcsection, nil
}

func (cluster *Cluster) openSVCAppTemplateSectionMap(app *App) (map[string]map[string]string, error) {
	if app.AppConfig.ProvAppDockerImg == "" {
		return nil, errors.New("App image is not defined in app config")
	}
	if err := cluster.validateAppDeploymentForService(app); err != nil {
		return nil, fmt.Errorf("app %s: %w", app.Name, err)
	}

	deployment := app.AppConfig.Deployment

	containernum := 1
	svcsection := make(map[string]map[string]string)
	svcsection["DEFAULT"] = cluster.OpenSVCGetAppDefaultSection(app)
	if cluster.engineServerOfApp(app) != nil {
		// a monitored engine: its cap lives on the om3 PG slice like a database server's
		// (GenerateDBTemplateV3), from prov-db-*, moved live by the dynamic resize
		svcsection["DEFAULT"]["pg_mem_limit"] = strconv.FormatInt(int64(cluster.GetDBContainerMemoryCapMB())*1024*1024, 10)
		if q := OpenSVCCPUQuotaKeyword(cluster.cpuQuotaCoresOnNode(serverNode(cluster.engineServerOfApp(app)), cluster.GetDBContainerCPUCapCores())); q != "" {
			svcsection["DEFAULT"]["pg_cpu_quota"] = q
		}
	} else if cluster.appCapOnSlice(app) {
		// a live-resized app (prov-app-dynamic-resource) without a docker cap: its cap lives
		// on the om3 PG slice like a database server's, moved live by openSVCResizeApp
		for k, v := range cluster.appPGKeywords(app) {
			svcsection["DEFAULT"][k] = v
		}
	}
	svcsection["ip#01"] = cluster.OpenSVCGetNetSection()
	svcsection, err := cluster.OpenSVCGetAppVolumeSections(svcsection, app)
	if err != nil {
		return nil, err
	}
	svcsection[fmt.Sprintf("container#%02d", containernum)] = cluster.OpenSVCGetNamespaceContainerSection(app.GetStartTimeout())

	for _, gc := range deployment.Storages.GitClones {
		if gc.Volume == nil {
			if vol, err := deployment.GetVolumeByName(gc.VolumeName); err == nil {
				gc.Volume = vol
			} else {
				return nil, fmt.Errorf("Git clone volume %s not found in deployment", gc.VolumeName)
			}
		}
		containernum++
		sectionName := fmt.Sprintf("container#%02dinit%s", containernum, gc.Name)
		svcsection[sectionName] = cluster.OpenSVCGetAppGitInitContainerSection(app, gc)
	}

	for _, s3m := range deployment.Storages.S3Mounts {
		if s3m.Volume == nil {
			if vol, err := deployment.GetVolumeByName(s3m.VolumeName); err == nil {
				s3m.Volume = vol
			} else {
				return nil, fmt.Errorf("S3 mount volume %s not found in deployment", s3m.VolumeName)
			}
		}

		if _, err := cluster.resolveS3MountProvisioningEndpoint(app, s3m); err != nil {
			return nil, err
		}

		containernum++
		sectionName := fmt.Sprintf("container#%02dinit%s", containernum, s3m.Name)
		svcsection[sectionName] = cluster.OpenSVCGetAppS3MountContainerSection(app, s3m)
	}

	appContainer, err := cluster.OpenSVCGetAppContainerSection(app)
	if err != nil {
		return nil, fmt.Errorf("app %s: %w", app.Name, err)
	}
	svcsection["container#app"] = appContainer
	cluster.openSVCAddAppJobsSections(svcsection, app, &containernum)
	cluster.openSVCAddAppReloadSection(svcsection, app) // the template's APP_RELOAD_COMMAND, run by a live resize
	// APU (Compute) + internal network sensor sidecar, same gate as the proxy one (the
	// monitoring-system-resources off-switch, T14). Needs the script key published in the
	// namespace `env` object (openSVCPublishAppJobScript, done by the V3 provision).
	if cluster.Conf.MonitoringSystemResources && cluster.engineServerOfApp(app) == nil {
		// an engine that is a monitored server reports DBU through its jobs sidecar: no
		// APU sensor, the service is counted once
		svcsection["container#sensor"] = cluster.OpenSVCGetAppSensorContainerSection(app, appJobScriptKey())
	}
	// an image listening on IPv4 only, on an IPv6-only network (app-ipv6-forward-ports)
	if fwd := cluster.openSVCAppIPv6ForwardSection(app); fwd != nil {
		svcsection["container#v6fwd"] = fwd
	}
	svcsection["env"] = cluster.OpenSVCGetAppEnvSection(app)
	// the sandbox runtime on every container of the client's image (prov-app-docker-runtime)
	// unless the instance admin trusts the app (prov-app-docker-trusted)
	if err := cluster.applyAppDockerRuntime(svcsection, app); err != nil {
		return nil, fmt.Errorf("app %s: %w", app.Name, err)
	}
	if err := validateAppServiceSections(svcsection); err != nil {
		return nil, fmt.Errorf("app %s: %w", app.Name, err)
	}

	return svcsection, nil
}

// appJobScriptKey names the `env` config key carrying the embedded app_job.sh for app
// sensor sidecars: APP_JOB_SCRIPT_<8 hex of the content hash>. A key is never rewritten --
// a new script version is a new key, and the sidecar command references the key it was
// provisioned with.
func appJobScriptKey() string {
	b, err := share.EmbededDbModuleFS.ReadFile("scripts/app_job.sh")
	if err != nil {
		return "APP_JOB_SCRIPT"
	}
	return "APP_JOB_SCRIPT_" + misc.GetMD5HashFromBytes(b)[:8]
}

// openSVCEnsureSensorPrerequisites makes sure a namespace can run the sensor sidecar: the
// `env` SECRET holds SENSOR_API_KEY (the derived system credential the sidecar logs in with)
// and the `env` CONFIG holds the current app_job.sh under appJobScriptKey(). Idempotent and
// called at every app/proxy provision, because the maps routine only adds keys when it
// creates the objects: a namespace provisioned before the sensor existed never got the key
// (live curepipe 2026-10-04: the sidecar ran and exited "missing env"), so neither its
// proxies nor its apps ever reported.
func (cluster *Cluster) openSVCEnsureSensorPrerequisites(svc opensvc.Collector) error {
	if !cluster.Conf.MonitoringSystemResources {
		return nil
	}
	if k := cluster.GetSystemAPIKey(); k != "" {
		if err := cluster.openSVCPublishEnvSecret(svc, "SENSOR_API_KEY", k); err != nil {
			return fmt.Errorf("publish sensor credential key: %w", err)
		}
	}
	return cluster.openSVCPublishAppJobScript(svc)
}

// openSVCPublishEnvSecret writes key=value in the namespace's `env` SECRET when it is not there
// with that value. V3: create-or-update, but only when the key differs: the daemon restarts
// every service that reads a rewritten key, everywhere, even on an identical value (live
// status app 2026-10-28: each definition refresh restarted all its flex instances). V2: an
// existing key is fine. The value is never logged. A failed read (missing key or not) falls
// through to the write: converging on the right value beats skipping it, at the cost of one
// restart of the readers.
func (cluster *Cluster) openSVCPublishEnvSecret(svc opensvc.Collector, key, value string) error {
	if svc.IsV3() {
		if cur, err := svc.GetSecretKeyValueV3(cluster.Name, "env", key); err == nil && string(cur) == value {
			return nil
		}
	}
	if err := svc.CreateSecretKeyValue(cluster.Name, "env", key, value); err != nil && !isOpenSVCAlreadyExists(err) {
		return err
	}
	return nil
}

// openSVCEnsureSensorPrerequisitesLogged runs openSVCEnsureSensorPrerequisites before a
// definition refresh; a failure is reported and the refresh goes on, as at provision.
func (cluster *Cluster) openSVCEnsureSensorPrerequisitesLogged(svc opensvc.Collector, serviceName string) {
	if err := cluster.openSVCEnsureSensorPrerequisites(svc); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn,
			"Sensor prerequisites of %s not published: %s", serviceName, err)
	}
}

// openSVCEnsureAppNamespaceEnv makes sure the namespace `env` config and secret objects
// exist and tell where replication-manager is. The database provisioning creates them
// (OpenSVCCreateMaps); a namespace that only ever had apps never got them, so the sensor
// sidecar and the jobs init container started without REPLICATION_MANAGER_URL (live
// pgtest 2026-10-05: wget "bad address", an empty URL). Idempotent; an error is logged, the app
// provisioning goes on.
func (cluster *Cluster) openSVCEnsureAppNamespaceEnv(svc opensvc.Collector, agent string) {
	if err := svc.CreateConfig(cluster.Name, "env", agent); err != nil && !isOpenSVCAlreadyExists(err) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "Can not create the namespace env config: %s", err)
		return
	}
	if err := svc.CreateSecret(cluster.Name, "env", agent); err != nil && !isOpenSVCAlreadyExists(err) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "Can not create the namespace env secret: %s", err)
	}
	url := cluster.Conf.MonitorAPIURL()
	if err := svc.CreateConfigKeyValue(cluster.Name, "env", "REPLICATION_MANAGER_URL", url); err != nil && !isOpenSVCAlreadyExists(err) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "Can not add key to config: %s %s ", "REPLICATION_MANAGER_URL", err)
	}
}

// openSVCPublishAppJobScript makes sure the namespace `env` config object holds the current
// app_job.sh under appJobScriptKey(). Idempotent: an existing key is left alone.
func (cluster *Cluster) openSVCPublishAppJobScript(svc opensvc.Collector) error {
	key := appJobScriptKey()
	// Version-dispatching helpers (V3 daemon API over h2, V2 relay otherwise): the V2 ones
	// fail "tls: no application protocol" against an om3 daemon (live, forgejo1 2026-10-04).
	if keys, err := svc.ListConfigKeys(cluster.Name, "env"); err == nil {
		for _, k := range keys {
			if k == key {
				return nil
			}
		}
	}
	b, err := share.EmbededDbModuleFS.ReadFile("scripts/app_job.sh")
	if err != nil {
		return err
	}
	if err := svc.CreateConfigKeyValue(cluster.Name, "env", key, string(b)); err != nil {
		return fmt.Errorf("publish app sensor script key %s: %w", key, err)
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Published app sensor script as config key env/%s", key)
	return nil
}

func (cluster *Cluster) OpenSVCGetAppTemplateV2(app *App) ([]byte, error) {
	svcsection, err := cluster.OpenSVCGetAppTemplateSectionMap(app)
	if err != nil {
		return []byte(""), err
	}

	svcsectionJson, err := json.MarshalIndent(svcsection, "", "\t")
	if err != nil {
		return []byte(""), err
	}

	return svcsectionJson, nil
}

func (cluster *Cluster) OpenSVCGetAppTemplateV3(app *App) ([]byte, error) {
	svcsection, err := cluster.OpenSVCGetAppTemplateSectionMap(app)
	if err != nil {
		return nil, err
	}

	cfg := ini.Empty()

	sectionNames := make([]string, 0, len(svcsection))
	for k := range svcsection {
		sectionNames = append(sectionNames, k)
	}
	sort.Strings(sectionNames)

	for _, sectionName := range sectionNames {
		kv := svcsection[sectionName]
		sec, err := cfg.NewSection(sectionName)
		if err != nil {
			return nil, err
		}
		keys := make([]string, 0, len(kv))
		for k := range kv {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			_, err := sec.NewKey(k, kv[k])
			if err != nil {
				return nil, err
			}
		}
	}

	var buf bytes.Buffer
	_, err = cfg.WriteTo(&buf)
	if err != nil {
		return nil, err
	}

	return buf.Bytes(), nil
}

func (cluster *Cluster) OpenSVCGetAppVolumeSections(basemap map[string]map[string]string, app *App) (map[string]map[string]string, error) {

	appcnf := app.AppConfig
	if appcnf == nil {
		return basemap, nil
	}

	deployment := appcnf.Deployment
	if len(deployment.Storages.Volumes) == 0 {
		return basemap, nil
	}

	deployment.Paths.Sort()
	pathmap := deployment.Paths.GetVolumeDirs()

	poolList, err := cluster.OpenSVCGetPoolInfoListFresh()
	if err != nil {
		return nil, fmt.Errorf("failed to fetch OpenSVC pool list before app volume provisioning: %w", err)
	}
	if len(poolList) == 0 {
		return nil, errors.New("OpenSVC pool list is empty; cannot provision app volumes")
	}

	poolSet := make(map[string]opensvc.PoolInfo, len(poolList))
	for _, pool := range poolList {
		if pool.Name != "" {
			poolSet[pool.Name] = pool
		}
	}

	seq := 1
	memberPool := cluster.engineMemberVolumePool(appcnf) // a replicated engine member: its DRBD volumes on the local data pool (#1925)
	for _, vol := range deployment.Storages.Volumes {
		if memberPool != "" && isFailoverPool(poolSet, vol.PoolName) && vol.PoolName != memberPool {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Volume %s of engine server %s: pool %s of the template replaced by the cluster's data pool %s (replicated member, own data, no failover move)", vol.Name, app.Name, vol.PoolName, memberPool)
			v := *vol
			v.PoolName = memberPool
			vol = &v
		}
		poolInfo, ok := poolSet[vol.PoolName]
		if !ok {
			return nil, fmt.Errorf("OpenSVC pool %q not found in runtime pool list", vol.PoolName)
		}

		basemap["volume#"+strconv.Itoa(seq)] = openSVCAppVolumeSection(vol, pathmap, poolInfo.Shared)
		seq++
	}

	return basemap, nil
}

// isFailoverPool: a pool whose volumes move with an instance (drbd), by the capabilities
// the orchestrator reports for it when known, else by its name.
func isFailoverPool(poolSet map[string]opensvc.PoolInfo, name string) bool {
	if p, ok := poolSet[name]; ok {
		for _, c := range p.Capabilities {
			if strings.EqualFold(c, "drbd") {
				return true
			}
		}
	}
	return strings.Contains(strings.ToLower(name), "drbd")
}

// openSVCAppVolumeSection builds the OpenSVC "volume#N" section for a single
// saved app volume row. It merges the row's own VolumeDir tokens (split via
// vol.GetVolumeDirs(), one OpenSVC "directories" entry per token) with any
// extra directories derived from deployment.Paths.GetVolumeDirs(), so a
// merged multi-pool row (e.g. VolumeDir = "etc log var data") is emitted as
// separate top-level directories instead of one literal name containing
// spaces.
func openSVCAppVolumeSection(vol *config.Volume, pathmap map[string][]string, shared bool) map[string]string {
	svcvol := make(map[string]string)
	svcvol["name"] = vol.Name
	svcvol["pool"] = vol.PoolName
	if vol.Size != "" {
		svcvol["size"] = vol.Size + "g"
	} else {
		svcvol["size"] = "{env.size}"
	}
	if shared {
		svcvol["shared"] = "true"
	}

	// Use set to avoid duplicate directories
	directorySet := make(map[string]struct{})

	for _, baseDir := range vol.GetVolumeDirs() {
		directorySet[baseDir] = struct{}{}
	}
	if mappedPaths, ok := pathmap[vol.Name]; ok {
		for _, path := range mappedPaths {
			// if path is not end with "/", get parent directory
			if !strings.HasSuffix(path, "/") {
				path = filepath.Dir(path) + "/"
			}
			directorySet[filepath.Join(path)] = struct{}{}
		}
	}

	// Join unique directory list
	dirs := make([]string, 0, len(directorySet))
	for dir := range directorySet {
		dirs = append(dirs, dir)
	}

	sort.Strings(dirs) // Optional: consistent order
	svcvol["directories"] = strings.Join(dirs, " ")
	// Owner of the directories, for images running as a non-root user (#1870 live: rustfs).
	if v := strings.TrimSpace(vol.User); v != "" {
		svcvol["user"] = v
	}
	if v := strings.TrimSpace(vol.Group); v != "" {
		svcvol["group"] = v
	}
	if v := strings.TrimSpace(vol.DirPerm); v != "" {
		svcvol["dirperm"] = v
	}
	return svcvol
}

func (cluster *Cluster) OpenSVCFoundAppAgent(app *App) (opensvc.Host, error) {
	svc := cluster.OpenSVCConnect()
	svc.ProvAppAgents = cluster.GetAppAgents(app.AppConfig)

	agents, err := svc.GetNodes()
	if err != nil {
		cluster.SetState("ERR00082", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00082"], err), ErrFrom: "TOPO"})
	}
	var clusteragents []opensvc.Host
	var agent opensvc.Host
	for _, node := range agents {
		if strings.Contains(svc.ProvAppAgents, node.Node_name) {
			clusteragents = append(clusteragents, node)
		}
	}
	if len(clusteragents) == 0 {
		return agent, errors.New("Indice not found in apps agent list")
	}
	for i, srv := range cluster.Apps {
		if srv.GetId() == app.GetId() {
			return clusteragents[i%len(clusteragents)], nil
		}
	}
	return agent, errors.New("Indice not found in apps agent list")
}

func (cluster *Cluster) OpenSVCPushAppVariableMaps(app *App) error {
	// a monitor-only app has no config or secret object of ours: creating them would write
	// into the namespace of a service that is not ours
	if err := cluster.refuseMonitorOnlyApp(app); err != nil {
		return err
	}
	// Agent is used only for the object-creation step (CreateSecret/CreateConfig).
	// On V3 the agent argument is ignored entirely; on V2 it becomes the o-node
	// header, with an empty string falling back to "ANY". Key-value writes always
	// use ANY. So we try to resolve the agent but do not block on failure.
	agentName := ""
	if agent, err := cluster.OpenSVCFoundAppAgent(app); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn,
			"Could not resolve agent for app %q (configured agents: %s): %v — proceeding with agent=ANY",
			app.Name, cluster.GetAppAgents(app.AppConfig), err)
	} else {
		agentName = agent.Node_name
	}
	if err := cluster.OpenSVCCreateAppVariableMaps(agentName, app); err != nil {
		return err
	}
	return cluster.openSVCMarkAppMaps(app)
}

// appMapsMarkerPrefix names the key of an app's config object that records which rendering of its
// variable maps it holds: <prefix><appMapsDigest>. The state lives in the orchestrator, so a
// repman killed between a plan change and a restart, or a change made while it was down, is still
// seen (F5: what the orchestrator holds, not what repman remembers).
const appMapsMarkerPrefix = "repman-maps-"

// appMapsDigest is a digest of what repman renders into the app's variable maps now: its plan
// (memory, cores), its configurator's script (heap, caches) and its deployment variables as stored.
func (cluster *Cluster) appMapsDigest(app *App) string {
	h := sha256.New()
	if app.AppConfig != nil {
		fmt.Fprintf(h, "mem=%s\ncores=%s\n", cluster.GetAppMemory(app.AppConfig), cluster.GetAppCores(app.AppConfig))
		if app.AppConfig.Deployment != nil {
			vars := make([]string, 0, len(app.AppConfig.Deployment.Variables))
			for _, v := range app.AppConfig.Deployment.Variables {
				vars = append(vars, v.Type+"|"+v.Name+"|"+v.Value)
			}
			sort.Strings(vars)
			fmt.Fprintf(h, "%s\n", strings.Join(vars, "\n"))
		}
	}
	if app.ConfiguratorType() != "" {
		script, err := cluster.AppConfiguratorScript(app)
		fmt.Fprintf(h, "script=%s err=%v\n", script, err)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// openSVCMarkAppMaps records in the app's config object the rendering its maps were just pushed
// from, and drops the markers of former ones.
func (cluster *Cluster) openSVCMarkAppMaps(app *App) error {
	svc := cluster.OpenSVCConnect()
	marker := appMapsMarkerPrefix + cluster.appMapsDigest(app)
	if err := svc.CreateConfigKeyValue(cluster.Name, app.Name, marker, time.Now().UTC().Format(time.RFC3339)); err != nil {
		return fmt.Errorf("maps pushed, their marker not written: %w", err)
	}
	keys, err := svc.ListConfigKeys(cluster.Name, app.Name)
	if err != nil {
		return nil // the new marker is there; an old one left is harmless (it names another rendering)
	}
	for _, k := range keys {
		if strings.HasPrefix(k, appMapsMarkerPrefix) && k != marker {
			_ = svc.DeleteConfigKeyValue(cluster.Name, app.Name, k)
		}
	}
	return nil
}

// OpenSVCAppConfigCurrent: the app's config object holds the marker of what repman renders now.
func (cluster *Cluster) OpenSVCAppConfigCurrent(app *App) (bool, error) {
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		return false, ErrOrchestratorNotSupported
	}
	svc := cluster.OpenSVCConnect()
	keys, err := svc.ListConfigKeys(cluster.Name, app.Name)
	if err != nil {
		return false, err
	}
	marker := appMapsMarkerPrefix + cluster.appMapsDigest(app)
	for _, k := range keys {
		if k == marker {
			return true, nil
		}
	}
	return false, nil
}

// OpenSVCUpdateAppConfig is update-opensvc-config: it pushes the app's config/secret maps,
// then, on OpenSVC v3, refreshes the service definition of a provisioned app, so the scoped
// keywords of per-agent values follow their keys and a recreate of the container applies
// them, however it is recreated (#2282). An app whose service does not exist yet only gets
// its maps, as before. On v2, which has no in-place refresh, the environment keywords are
// set on the live object instead (openSVCUpdateAppEnvironmentV2).
func (cluster *Cluster) OpenSVCUpdateAppConfig(app *App) error {
	if err := cluster.OpenSVCPushAppVariableMaps(app); err != nil {
		return err
	}
	svc := cluster.OpenSVCConnect()
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		return nil
	}
	if !svc.IsV3() {
		return cluster.openSVCUpdateAppEnvironmentV2(svc, app)
	}
	parts := strings.SplitN(app.ServiceName, "/", 3)
	if len(parts) != 3 {
		return fmt.Errorf("config/secret maps updated, service definition not refreshed: invalid service name %q", app.ServiceName)
	}
	if _, err := svc.GetObjectConfigFileV3(parts[0], parts[1], parts[2]); err != nil {
		var se *opensvc.StatusError
		if errors.As(err, &se) && se.StatusCode == http.StatusNotFound {
			return nil // not provisioned: the provisioning writes the definition
		}
		return fmt.Errorf("config/secret maps updated, service definition not checked: %w", err)
	}
	if err := cluster.OpenSVCUpdateAppTemplate(app); err != nil {
		return fmt.Errorf("config/secret maps updated, service definition not refreshed: %w", err)
	}
	return nil
}

// openSVCUpdateAppEnvironmentV2 is the v2 counterpart of the definition refresh of
// update-opensvc-config: the environment keywords of container#app, the default and the
// per-agent ones as the template renders them, are set on the live object, and the
// per-agent ones of the other cluster nodes unset. The agent of o-node ANY writes them and
// copies them to the other nodes; the next start of an instance uses them (#2282).
func (cluster *Cluster) openSVCUpdateAppEnvironmentV2(svc opensvc.Collector, app *App) error {
	exists, err := svc.ObjectExistsV2(app.ServiceName, app.Agent)
	if err != nil {
		return fmt.Errorf("config/secret maps updated, service definition not checked: %w", err)
	}
	if !exists {
		return nil // not provisioned: the provisioning writes the definition
	}
	hosts, err := svc.GetNodes()
	if err != nil {
		return fmt.Errorf("config/secret maps updated, service definition not refreshed: %w", err)
	}
	nodes := make([]string, 0, len(hosts))
	for _, h := range hosts {
		nodes = append(nodes, h.Node_name)
	}
	// the whole definition is rendered through OpenSVCGetAppTemplateSectionMap, as on v3:
	// a refused value raises APPERR012 and a good one clears it on this path too
	svcsection, err := cluster.OpenSVCGetAppTemplateSectionMap(app)
	if err != nil {
		return fmt.Errorf("config/secret maps updated, service definition not refreshed: %w", err)
	}
	set, unset := appEnvironmentKeywordsV2(svcsection["container#app"], nodes)
	if len(set) == 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Environment keywords of %s left as they are: none rendered for prov-db-service-type %q", app.ServiceName, cluster.Conf.ProvType)
		return nil
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Setting the environment keywords of %s", app.ServiceName)
	if err := svc.SetServiceConfigKeysCheckedV2(app.ServiceName, "ANY", set); err != nil {
		return fmt.Errorf("config/secret maps updated, service definition not refreshed: %w", err)
	}
	if len(unset) > 0 {
		if err := svc.UnsetServiceConfigKeysCheckedV2(app.ServiceName, "ANY", unset); err != nil {
			return fmt.Errorf("config/secret maps updated, service definition not refreshed: %w", err)
		}
	}
	return nil
}

// appEnvironmentKeywordsV2 returns, from a rendered container#app section, the set entries
// of its environment keywords (section.keyword=value) and the unset entries of the
// per-agent keywords that nodes without a value of their own may still carry. A keyword the
// section does not render (no container environment for a prov-db-service-type other than
// docker or podman) is neither set nor unset, so the live one stays as it is.
func appEnvironmentKeywordsV2(section map[string]string, nodes []string) (set, unset []string) {
	const prefix = "container#app."
	for _, kw := range []string{"configs_environment", "secrets_environment"} {
		def, ok := section[kw]
		if !ok {
			continue
		}
		set = append(set, prefix+kw+"="+def)
		var scoped []string
		for k := range section {
			if strings.HasPrefix(k, kw+"@") {
				scoped = append(scoped, k)
			}
		}
		sort.Strings(scoped)
		for _, k := range scoped {
			set = append(set, prefix+k+"="+section[k])
		}
		for _, n := range nodes {
			if _, ok := section[kw+"@"+n]; !ok {
				unset = append(unset, prefix+kw+"@"+n)
			}
		}
	}
	return set, unset
}

func (cluster *Cluster) FoundAllAppAgents(app *App) ([]opensvc.Host, error) {
	svc := cluster.OpenSVCConnect()
	svc.ProvAppAgents = cluster.GetAppAgents(app.AppConfig)

	agents, err := svc.GetNodes()
	if err != nil {
		cluster.SetState("ERR00082", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00082"], err), ErrFrom: "TOPO"})
	}
	var clusteragents []opensvc.Host
	for _, node := range agents {
		if strings.Contains(svc.ProvAppAgents, node.Node_name) {
			clusteragents = append(clusteragents, node)
		}
	}
	if len(clusteragents) == 0 {
		return nil, errors.New("Indice not found in apps agent list")
	}

	return clusteragents, nil
}

func (cluster *Cluster) OpenSVCGetAppEnvSection(app *App) map[string]string {
	appcnf := app.AppConfig
	svcenv := make(map[string]string)

	// Cluster values section
	svcenv["base_dir"] = "/srv/{namespace}-{svcname}"
	svcenv["mrm_api_addr"] = cluster.Conf.MonitorAddress + ":" + cluster.Conf.HttpPort
	svcenv["mrm_cluster_name"] = cluster.GetClusterName()

	svcenv["nodes"] = strings.ReplaceAll(cluster.GetAppAgents(appcnf), ",", " ")
	svcenv["size"] = cluster.GetAppDisk(appcnf) + "g"
	svcenv["app_img"] = appcnf.ProvAppDockerImg
	// APU compute sensor identity (kind=app). NON-secret only: the sensor's derived
	// `system` API key must NOT live in svcenv (the service config is pushed to git) --
	// it is injected via the OpenSVC secret channel (secrets_environment), like the DB's
	// MYSQL_ROOT_PASSWORD.
	svcenv["sensor_kind"] = string(KindApp)
	svcenv["sensor_name"] = app.Name

	return svcenv
}

func (cluster *Cluster) OpenSVCGetAppDefaultSection(app *App) map[string]string {
	appcnf := app.AppConfig
	svcdefault := make(map[string]string)

	svcdefault["nodes"] = strings.ReplaceAll(cluster.GetAppAgents(appcnf), ",", " ")
	nodes := strings.Split(svcdefault["nodes"], " ")

	if appcnf.ProvAppHATopology == "flex" {
		svcdefault["topology"] = "flex"
		svcdefault["flex_primary"] = nodes[0]
		svcdefault["flex_target"] = strconv.Itoa(len(nodes))
	} else {
		svcdefault["rollback"] = "false"
	}

	svcdefault["orchestrate"] = "ha"
	svcdefault["app"] = cluster.Conf.ProvCodeApp
	svcdefault["priority"] = openSVCPriorityApp
	if isDatabaseEngineApp(appcnf) {
		svcdefault["priority"] = openSVCPriorityDatabase // an engine server is a database
	}
	return svcdefault
}

// OpenSVCGetAppContainerSection renders container#app. It fails when the app's docker cap
// (memory, cores) is not a number: the container is never rendered uncapped.
func (cluster *Cluster) OpenSVCGetAppContainerSection(app *App) (map[string]string, error) {
	svccontainer := make(map[string]string)
	if cluster.Conf.ProvType == "docker" || cluster.Conf.ProvType == "podman" {
		svccontainer["tags"] = ""
		svccontainer["netns"] = "container#01"
		svccontainer["rm"] = "true"
		svccontainer["image"] = "{env.app_img}"
		svccontainer["type"] = cluster.Conf.ProvType
		// The orchestrator's own start timeout is short for a large image: the app's
		// prov-app-start-timeout (else the cluster default) bounds both the pull and the start.
		svccontainer["start_timeout"] = app.GetStartTimeout()
		svccontainer["pull_timeout"] = app.GetStartTimeout() // the image pull after a purge, same budget (frappe/erpnext exceeded the 2m default, 2026-10-08)
		svccontainer["pull_timeout"] = app.GetStartTimeout()
		if app.AppConfig.ProvAppHATopology == "failover" {
			svccontainer["shared"] = "true"
		}

		if app.AppConfig.ProvAppDockerCmd != "" {
			svccontainer["run_command"], _ = app.ClusterGroup.ParseAppTemplate(app.AppConfig.ProvAppDockerCmd, app.AppClusterSubstitute)
		}

		if cluster.Conf.ProvDBDockerRunArgsLimit && cluster.engineServerOfApp(app) == nil {
			// a plain app keeps the docker limit of its own plan; a monitored engine
			// (PostgreSQL) never carries one: its cap lives on the om3 PG slice like a
			// MariaDB server's (DEFAULT section), moved live by the dynamic resize (pg1 ran
			// at 1 CPU / 1 GB under a 4 GB configuration with the app plan's docker cap)
			// memory and cores are client settings: only numbers reach run_args, anything
			// else stops the rendering (validateAppDeploymentForService refuses it first)
			limits, err := cluster.appRunArgsLimits(app)
			if err != nil {
				return nil, err
			}
			svccontainer["run_args"] = svccontainer["run_args"] + " " + limits // the rendered form of before, unchanged
		}

		svccontainer["volume_mounts"] = strings.TrimSpace(cluster.GetOpenSVCDeploymentPathMapping(app) + " " + postgresWalArchiveMount(app))
		svccontainer["configs_environment"] = app.GetOpenSVCDeploymentAppEnv("env")
		svccontainer["secrets_environment"] = appSecretsEnvironment(app)
		// per-agent values (#2282): OpenSVC scopes keywords to a node, not the keys of a
		// cfg/sec object, so the <NAME>@<agent> key is mapped onto <NAME> by a keyword
		// scoped to that agent, which replaces the default keyword on that node
		for agent, m := range appConditionalEnvironment(app) {
			if len(m.cfg) > 0 {
				svccontainer["configs_environment@"+agent] = strings.Join(append([]string{svccontainer["configs_environment"]}, m.cfg...), " ")
			}
			if len(m.sec) > 0 {
				svccontainer["secrets_environment@"+agent] = strings.Join(append([]string{svccontainer["secrets_environment"]}, m.sec...), " ")
			}
		}
	}
	return svccontainer, nil
}

// appConditionalMappings holds, for one agent, the environment mappings that apply the
// agent's own value of each variable: <NAME>=<app>/<NAME>@<agent>.
type appConditionalMappings struct {
	cfg []string
	sec []string
}

// appConditionalEnvironment returns, per agent, the mappings for the app's variables that
// carry a per-agent value (Conditional). The keys themselves are written by
// OpenSVCCreateAppVariableMaps.
func appConditionalEnvironment(app *App) map[string]*appConditionalMappings {
	res := make(map[string]*appConditionalMappings)
	if app == nil || app.Name == "" || app.AppConfig == nil || app.AppConfig.Deployment == nil {
		return res
	}
	for _, v := range app.AppConfig.Deployment.Variables {
		if v.Name == "" || strings.ContainsAny(v.Name, " \t\n=@") {
			continue // not mappable in a space-separated keyword
		}
		for _, cd := range v.Conditional {
			if cd.Agent == "" || strings.ContainsAny(cd.Agent, " \t\n=@/") {
				continue
			}
			m := res[cd.Agent]
			if m == nil {
				m = &appConditionalMappings{}
				res[cd.Agent] = m
			}
			mapping := fmt.Sprintf("%s=%s/%s@%s", v.Name, app.Name, v.Name, cd.Agent)
			if v.Type == config.VariableTypeSecret {
				m.sec = append(m.sec, mapping)
			} else {
				m.cfg = append(m.cfg, mapping)
			}
		}
	}
	return res
}

// staleConditionalKeys returns the keys of a cfg (secret=false) or sec (secret=true) object
// that hold a per-agent value no longer set: <NAME>@<agent> where <NAME> is a variable of
// that type and <agent> is not in its Conditional. Any other key, including one that is a
// variable name itself, is left alone.
func staleConditionalKeys(vars config.VariableMaps, existing []string, secret bool) []string {
	names := make(map[string]bool, len(vars))
	current := make(map[string]map[string]bool)
	for _, v := range vars {
		names[v.Name] = true
		if (v.Type == config.VariableTypeSecret) != secret {
			continue
		}
		agents := make(map[string]bool, len(v.Conditional))
		for _, cd := range v.Conditional {
			agents[cd.Agent] = true
		}
		current[v.Name] = agents
	}
	var stale []string
	for _, key := range existing {
		i := strings.LastIndex(key, "@")
		if i <= 0 || names[key] {
			continue
		}
		agents, ok := current[key[:i]]
		if !ok || agents[key[i+1:]] {
			continue
		}
		stale = append(stale, key)
	}
	return stale
}

func (cluster *Cluster) OpenSVCGetAppGitInitDefaultSection(app *App) map[string]string {
	svccontainer := make(map[string]string)
	if cluster.Conf.ProvType == "docker" || cluster.Conf.ProvType == "podman" {
		svccontainer["detach"] = "false"
		svccontainer["type"] = "docker"
		svccontainer["image"] = "alpine/git"
		svccontainer["netns"] = "container#01"
		svccontainer["rm"] = "true"
		svccontainer["start_timeout"] = "300s"
		svccontainer["pull_timeout"] = app.GetStartTimeout()
		svccontainer["optional"] = "true"
		svccontainer["entrypoint"] = "/bin/sh"
	}
	return svccontainer
}

func (cluster *Cluster) OpenSVCGetAppGitInitContainerSection(app *App, gc *config.GitClone) map[string]string {
	svccontainer := make(map[string]string)
	if cluster.Conf.ProvType == "docker" || cluster.Conf.ProvType == "podman" {
		svccontainer = cluster.OpenSVCGetAppGitInitDefaultSection(app)
		svccontainer["volume_mounts"] = fmt.Sprintf("/etc/localtime:/etc/localtime:ro %s:/bootstrap", gc.GetSourceVolumeName())
		svccontainer["secrets_environment"] = appSecretsEnvironment(app)
		svccontainer["configs_environment"] = app.GetOpenSVCDeploymentAppEnv(config.VariableTypeEnv)
		dirname := filepath.Join("/bootstrap", gc.GetSourcePath())

		// The clone is a fixed script: no client value is ever part of its text. The branch,
		// the repository and the credentials are read from the environment, each expanded
		// inside double quotes, so the shell never evaluates them ($(...), backticks, quotes
		// and ';' stay characters of the value); the directory is the script's first
		// argument; "--" ends git's options before the URL. The values are validated too
		// (ValidateGitBranch, ValidateGitRepository), and the variable names come from the
		// clone name, validated as an identifier (validateAppDeploymentForService).
		prefix := gc.GetVariablePrefix()
		url := "https://$" + prefix + config.GitVarSuffixRepo
		if cluster.Conf.GetDecryptedPassword(gc.Name, gc.GitPass) != "" {
			if strings.Contains(gc.GitRepo, "github.com") {
				url = "https://$" + prefix + config.GitVarSuffixPass + "@$" + prefix + config.GitVarSuffixRepo
			} else {
				url = "https://$" + prefix + config.GitVarSuffixUser + ":$" + prefix + config.GitVarSuffixPass + "@$" + prefix + config.GitVarSuffixRepo
			}
		}
		svccontainer["command"] = `-c 'rm -rf "$1" && mkdir "$1" && git clone -b "$` + prefix + config.GitVarSuffixBranch + `" -- "` + url + `" "$1"' sh ` + dirname
	}

	return svccontainer
}

func (cluster *Cluster) OpenSVCGetAppS3MountContainerSection(app *App, s3m *config.S3Mount) map[string]string {
	svccontainer := make(map[string]string)
	if cluster.Conf.ProvType == "docker" || cluster.Conf.ProvType == "podman" {
		svccontainer["type"] = "docker"
		svccontainer["rm"] = "true"
		svccontainer["image"] = "signal18/nfsmixr:latest"
		svccontainer["netns"] = "container#01"
		svccontainer["privileged"] = "true"
		// privileged: it gets the keys of its own mount only, under the names its entrypoint
		// reads (ENDPOINT, BUCKET, REGION, MOUNT_DIR, AWS_ACCESS_KEY, AWS_SECRET_KEY), never
		// the app's environment, whose variables are the client's
		svccontainer["configs_environment"] = s3m.GetVariableKeys(app.Name, config.VariableTypeEnv)
		svccontainer["secrets_environment"] = s3m.GetVariableKeys(app.Name, config.VariableTypeSecret)
		diskname := s3m.GetSourceVolumeName()
		if src, err := config.VolumeSource(diskname, s3m.VolumeDir); err == nil {
			svccontainer["volume_mounts"] = src + ":/mnt:rw,rshared"
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlErr, "App %s: refusing S3 mount: %v", app.Name, err)
		}
		svccontainer["run_command"] = "-o allow_other -o nonempty --use-content-type --uid " + s3m.MountUid() + " --gid " + s3m.MountGid() + " -f"
		svccontainer["blocking_post_provision"] = "sleep 3"
		svccontainer["blocking_post_start"] = "sleep 3"
	}
	return svccontainer
}

func (cluster *Cluster) getAppDeploymentVariableValue(app *App, key string) (string, bool) {
	if app == nil || app.AppConfig == nil || app.AppConfig.Deployment == nil {
		return "", false
	}

	for _, variable := range app.AppConfig.Deployment.Variables {
		if variable.Name != key {
			continue
		}

		if variable.Type == config.VariableTypeSecret {
			return cluster.Conf.GetDecryptedEmbedded(variable.Name, variable.Value), true
		}

		return variable.Value, true
	}

	return "", false
}

func (cluster *Cluster) resolveS3MountProvisioningEndpoint(app *App, s3m *config.S3Mount) (string, error) {
	if s3m == nil {
		return "", errors.New("S3 mount is nil")
	}
	// Provider-linked mounts are hydrated server-side (API add/modify paths) so
	// provisioning can safely consume the mount's effective endpoint/credentials.
	// Provisioning never calls provider GET/list APIs and does not depend on
	// credentials being returned to UI.

	if s3m.Endpoint != "" {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlDbg,
			"S3 mount %s uses custom endpoint %s – skipping sibling-app resolution", s3m.Name, s3m.Endpoint)
		return s3m.Endpoint, nil
	}

	if s3m.Node != nil {
		return "http://" + s3m.Node.GetS3Endpoint(), nil
	}

	prefix := s3m.GetVariablePrefix()
	legacyEndpoint, _ := cluster.getAppDeploymentVariableValue(app, prefix+config.S3VarSuffixEndpoint)
	if legacyEndpoint != "" {
		node, _ := cluster.GetAppByURL(legacyEndpoint)
		if node != nil {
			s3m.Node = node
			return "http://" + s3m.Node.GetS3Endpoint(), nil
		}
	}

	fallbackAccessKey := s3m.AccessKey
	fallbackSecretKey := s3m.SecretKey
	if fallbackAccessKey == "" {
		fallbackAccessKey, _ = cluster.getAppDeploymentVariableValue(app, prefix+config.S3VarSuffixAccessKey)
	}
	if fallbackSecretKey == "" {
		fallbackSecretKey, _ = cluster.getAppDeploymentVariableValue(app, prefix+config.S3VarSuffixSecretKey)
	}

	if legacyEndpoint != "" && fallbackAccessKey != "" && fallbackSecretKey != "" {
		s3m.Endpoint = legacyEndpoint
		s3m.AccessKey = fallbackAccessKey
		s3m.SecretKey = fallbackSecretKey
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn,
			"S3 mount %s sibling-app resolution failed; reusing legacy fallback credentials", s3m.Name)
		return legacyEndpoint, nil
	}

	return "", fmt.Errorf(
		"S3 mount %s: sibling-app unresolved and no fallback credentials available (endpoint=%q, access_key=%t, secret_key=%t)",
		s3m.Name,
		legacyEndpoint,
		fallbackAccessKey != "",
		fallbackSecretKey != "",
	)
}

func (cluster *Cluster) GetOpenSVCDeploymentPathMapping(app *App) string {
	var results []string
	appcnf := app.GetAppConfig()
	if appcnf == nil {
		return ""
	}

	deployment := appcnf.Deployment
	deployment.SortPaths()
	if len(deployment.Paths) == 0 {
		return ""
	}

	for _, path := range deployment.Paths {
		if path.SourceType != "" && path.SourceName != "" && path.VolumeName == "" {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn,
				"Skipping unresolved deployment path mapping dockerpath=%q name=%q parentname=%q srctype=%q srcname=%q srcpath=%q volumename=%q",
				path.DockerPath, path.Name, path.ParentName, path.SourceType, path.SourceName, path.SourcePath, path.VolumeName)
			continue
		}

		vol, err := deployment.GetVolumeByName(path.VolumeName)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn,
				"Skipping deployment path mapping dockerpath=%q name=%q volumename=%q srctype=%q srcname=%q: %v",
				path.DockerPath, path.Name, path.VolumeName, path.SourceType, path.SourceName, err)
			continue
		}

		mapping, err := path.SafeDockerMapping(vol.Name)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlErr,
				"App %s: refusing deployment path mapping dockerpath=%q: %v", app.Name, path.DockerPath, err)
			continue
		}
		results = append(results, mapping)
	}

	return strings.Join(results, " ")
}

func (cluster *Cluster) OpenSVCCreateAppVariableMaps(agent string, app *App) error {
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		return errors.New("No support of Maps in Collector API")
	}

	svc := cluster.OpenSVCConnect()

	err := svc.CreateSecret(cluster.Name, app.Name, agent)
	if err != nil {
		if isOpenSVCAlreadyExists(err) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Secret object already exists for app %s, proceeding with key upserts", app.Name)
		} else {
			return err
		}
	}

	err = svc.CreateConfig(cluster.Name, app.Name, agent)
	if err != nil {
		if isOpenSVCAlreadyExists(err) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Config object already exists for app %s, proceeding with key upserts", app.Name)
		} else {
			return err
		}
	}

	var keyErrs []error

	addKeyErr := func(err error) {
		if err != nil {
			keyErrs = append(keyErrs, err)
		}
	}

	for _, v := range app.AppConfig.Deployment.Variables {
		if v.Type == "secret" {
			err = svc.CreateSecretKeyValue(cluster.Name, app.Name, v.Name, cluster.Conf.GetDecryptedEmbedded(v.Name, v.Value))
			if err == nil {
				cluster.reportOrchestratorSecret(app.Name, v.Name, cluster.Conf.GetDecryptedEmbedded(v.Name, v.Value))
			}
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not add key to secret: %s %s ", v.Name, err)
				addKeyErr(fmt.Errorf("secret key %q: %w", v.Name, err))
			}

			for _, cd := range v.Conditional {
				cdname := config.AgentVariableName(v.Name, cd.Agent)
				err = svc.CreateSecretKeyValue(cluster.Name, app.Name, cdname, cluster.Conf.GetDecryptedEmbedded(cdname, cd.Value))
				if err == nil {
					cluster.reportOrchestratorSecret(app.Name, cdname, cluster.Conf.GetDecryptedEmbedded(cdname, cd.Value))
				}
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not add conditional key to secret: %s %s ", cdname, err)
					addKeyErr(fmt.Errorf("secret key %q: %w", cdname, err))
				}
			}
		} else {
			err = svc.CreateConfigKeyValue(cluster.Name, app.Name, v.Name, cluster.Conf.GetDecryptedEmbedded(v.Name, v.Value))
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not add key to config: %s %s ", v.Name, err)
				addKeyErr(fmt.Errorf("config key %q: %w", v.Name, err))
			}

			for _, cd := range v.Conditional {
				cdname := config.AgentVariableName(v.Name, cd.Agent)
				err = svc.CreateConfigKeyValue(cluster.Name, app.Name, cdname, cluster.Conf.GetDecryptedEmbedded(cdname, cd.Value))
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not add conditional key to config: %s %s ", cdname, err)
					addKeyErr(fmt.Errorf("config key %q: %w", cdname, err))
				}
			}
		}
	}

	// A per-agent value removed from a variable leaves its <NAME>@<agent> key behind
	// (#2282). The key is inert once the template no longer maps it, so a failed cleanup
	// is a warning, never a map error: it must not block a provisioning.
	for _, obj := range []struct {
		kind   string
		secret bool
		list   func(namespace, service string) ([]string, error)
		del    func(namespace, service, key string) error
	}{
		{"secret", true, svc.ListSecretKeys, svc.DeleteSecretKeyValue},
		{"config", false, svc.ListConfigKeys, svc.DeleteConfigKeyValue},
	} {
		keys, err := obj.list(cluster.Name, app.Name)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "Can not list %s keys of app %s, removed per-agent values stay in place: %s", obj.kind, app.Name, err)
			continue
		}
		for _, key := range staleConditionalKeys(app.AppConfig.Deployment.Variables, keys, obj.secret) {
			if err := obj.del(cluster.Name, app.Name, key); err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "Can not remove per-agent %s key %s of app %s: %s", obj.kind, key, app.Name, err)
			} else {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Removed per-agent %s key %s of app %s", obj.kind, key, app.Name)
			}
		}
	}

	for _, gc := range app.AppConfig.Deployment.Storages.GitClones {
		prefix := gc.GetVariablePrefix()
		envs := gc.GetEnvVariables()
		for k, val := range envs {
			vName := prefix + k

			if k == config.GitVarSuffixRepo {
				if strings.HasPrefix(val, "http://") || strings.HasPrefix(val, "https://") {
					val = strings.TrimPrefix(val, "http://")
					val = strings.TrimPrefix(val, "https://")
				}
			}
			if k == config.GitVarSuffixBranch {
				if val == "" {
					val = "master"
				}
			}

			err = svc.CreateConfigKeyValue(cluster.Name, app.Name, vName, val)
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not add key to config: %s %s ", vName, err)
				addKeyErr(fmt.Errorf("config key %q: %w", vName, err))
			}
		}

		err = svc.CreateSecretKeyValue(cluster.Name, app.Name, prefix+config.GitVarSuffixPass, cluster.Conf.GetDecryptedPassword(gc.Name, gc.GitPass))
		if err == nil {
			cluster.reportOrchestratorSecret(app.Name, prefix+config.GitVarSuffixPass, cluster.Conf.GetDecryptedPassword(gc.Name, gc.GitPass))
		}
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not add key to secret: %s %s ", prefix+config.GitVarSuffixPass, err)
			addKeyErr(fmt.Errorf("secret key %q: %w", prefix+config.GitVarSuffixPass, err))
		}
	}

	for _, s3m := range app.AppConfig.Deployment.Storages.S3Mounts {
		effectiveEndpoint, err := cluster.resolveS3MountProvisioningEndpoint(app, s3m)
		if err != nil {
			return err
		}

		prefix := s3m.GetVariablePrefix()
		envs := s3m.GetEnvVariables()
		for k, val := range envs {
			vName := prefix + k
			if k == config.S3VarSuffixEndpoint {
				val = effectiveEndpoint
			} else if k == config.S3VarSuffixMountDir {
				if val == "" {
					val = "/mnt"
				}
			} else if k == config.S3VarSuffixRegion {
				if val == "" {
					val = "fr-east-1"
				}
			} else if k == config.S3VarSuffixBucket {
				if val == "" {
					val = app.Name
				}
			}

			err = svc.CreateConfigKeyValue(cluster.Name, app.Name, vName, val)
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not add key to config: %s %s ", vName, err)
				addKeyErr(fmt.Errorf("config key %q: %w", vName, err))
			}
		}

		err = svc.CreateSecretKeyValue(cluster.Name, app.Name, prefix+config.S3VarSuffixSecretKey, cluster.Conf.GetDecryptedPassword(s3m.Name, s3m.SecretKey))
		if err == nil {
			cluster.reportOrchestratorSecret(app.Name, prefix+config.S3VarSuffixSecretKey, cluster.Conf.GetDecryptedPassword(s3m.Name, s3m.SecretKey))
		}
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not add key to secret: %s %s ", prefix+config.S3VarSuffixSecretKey, err)
			addKeyErr(fmt.Errorf("secret key %q: %w", prefix+config.S3VarSuffixSecretKey, err))
		}
	}

	// App configurator (app_configurator.go): the files of the configurator type the app's
	// monitor declares, rendered from the database plan for an engine server (initialized from
	// the app plan the first time) or from the app's own plan, travel as one config key the
	// container start command writes out. initDBSizingFromEngineApp is a no-op for an app that
	// is not a server.
	if app.ConfiguratorType() != "" {
		cluster.initDBSizingFromEngineApp(app)
		script, err := cluster.AppConfiguratorScript(app)
		if err != nil {
			return err
		}
		err = svc.CreateConfigKeyValue(cluster.Name, app.Name, appConfiguratorScriptKey, script)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not add key to config: %s %s ", appConfiguratorScriptKey, err)
			addKeyErr(fmt.Errorf("config key %q: %w", appConfiguratorScriptKey, err))
		}
	}

	// PostgreSQL WAL archive (the binlog copy of PostgreSQL): follows backup-binlogs, read by
	// the start script (archive_mode, archive_command into the shared archive directory)
	if postgresWalArchiveMount(app) != "" {
		v := "off"
		if cluster.Conf.BackupBinlogs {
			v = "on"
		}
		if err = svc.CreateConfigKeyValue(cluster.Name, app.Name, "PG_WAL_ARCHIVE", v); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not add key to config: PG_WAL_ARCHIVE %s ", err)
			addKeyErr(fmt.Errorf("config key PG_WAL_ARCHIVE: %w", err))
		}
	}

	// Engine start script (app_jobs.go), run by the template's start command.
	if script := appStartScript(app); script != "" {
		err = svc.CreateConfigKeyValue(cluster.Name, app.Name, appStartScriptKey, script)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not add key to config: %s %s ", appStartScriptKey, err)
			addKeyErr(fmt.Errorf("config key %q: %w", appStartScriptKey, err))
		}
	}
	// Jobs sidecar (app_jobs.go): the engine's jobs script travels the same way.
	if script := appJobsScript(app); script != "" {
		err = svc.CreateConfigKeyValue(cluster.Name, app.Name, appJobsScriptKey, script)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not add key to config: %s %s ", appJobsScriptKey, err)
			addKeyErr(fmt.Errorf("config key %q: %w", appJobsScriptKey, err))
		}
	}

	if len(keyErrs) > 0 {
		return fmt.Errorf("partial map update for app %s: %d key(s) failed: %w", app.Name, len(keyErrs), errors.Join(keyErrs...))
	}
	return nil
}

// appRouteFragmentPrefix returns the shared prefix for all HAProxy fragment
// keys owned by this app, matching the origin/develop naming convention.
func appRouteFragmentPrefix(opensvcDNS string) string {
	return "haproxy.cfg.d/" + opensvcDNS + "_"
}

// withdrawGatewayRoutes deletes any HAProxy config fragments previously
// published for app from the shared gateway service.  Used to clean up stale
// fragments when an app is marked as gateway-conflicted so the live gateway
// state matches the blocked publication state.  Best-effort: errors are
// returned but logged by the caller as warnings rather than halting startup.
func (cluster *Cluster) withdrawGatewayRoutes(app *App) error {
	var errs []error
	for _, gwRef := range cluster.Conf.GatewayServices() { // #1873: every gateway
		gwNamespace, gwService, ok := config.GatewayServiceParts(gwRef)
		if !ok {
			continue
		}
		if err := cluster.withdrawGatewayRoutesOn(app, gwNamespace, gwService); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (cluster *Cluster) withdrawGatewayRoutesOn(app *App, gwNamespace, gwService string) error {
	svc := cluster.OpenSVCConnect()
	opensvcDNS := app.Name + "." + cluster.Name + ".svc." + cluster.Conf.ProvOrchestratorCluster
	ownerPrefix := appRouteFragmentPrefix(opensvcDNS)
	staleBranchPrefix := "haproxy.cfg.d/repman_" + cluster.Name + "_" + app.Name + "_"

	existingKeys, err := svc.ListConfigKeys(gwNamespace, gwService)
	if err != nil {
		return fmt.Errorf("cannot list gateway config keys for conflict withdrawal (app %s): %w", app.Name, err)
	}

	var errs []error
	for _, key := range existingKeys {
		if !strings.HasPrefix(key, ownerPrefix) && !strings.HasPrefix(key, staleBranchPrefix) {
			continue
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
			"Withdrawing stale gateway fragment key=%s for conflicted app %s", key, app.Name)
		if delErr := svc.DeleteConfigKeyValue(gwNamespace, gwService, key); delErr != nil {
			errs = append(errs, fmt.Errorf("failed to delete fragment key=%s (app %s): %w", key, app.Name, delErr))
		}
	}
	return errors.Join(errs...)
}

// sanitizeRouteNameToken replaces characters that are unsafe in HAProxy object
// names and OpenSVC config keys with '_', preserving HAProxy-safe chars
// ([A-Za-z0-9._:-]) so distinct CNAMEs remain distinct.
func sanitizeRouteNameToken(s string) string {
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '_' || r == '-' || r == '.' || r == ':' {
			return r
		}
		return '_'
	}, s)
}

func buildRouteObjectName(route config.Route, opensvcDNS string) string {
	if route.Mode == "port" {
		return opensvcDNS + "_" + sanitizeRouteNameToken(route.CName) + "_" + route.SourcePort + "_" + route.DestinationPort
	}
	return opensvcDNS + "_" + route.DestinationPort
}

// normalizeRouteCNAME lowercases a CNAME and trims surrounding whitespace and
// any trailing dot, matching the canonical DNS wire format used in HAProxy rules.
func normalizeRouteCNAME(cname string) string {
	return strings.ToLower(strings.TrimRight(strings.TrimSpace(cname), "."))
}

// buildGroupedHostRouteFragment generates a single HAProxy config fragment for
// all host routes sharing the same destination port.  Multiple CNAMEs produce
// multiple use_backend rules in the shared 'frontend https' block.  All CNAMEs
// are normalized before being emitted.
//
// A host route is always served over https by the gateway, so its backend tells the
// app with X-Forwarded-Proto (set, never added: a client cannot inject its own). An
// app that rebuilds its URL from the request otherwise believes it is plain http:
// Mattermost sent an http redirect_uri to its OAuth provider at the code exchange
// and every GitLab sign-in failed with invalid_grant (#2252). The gateway's head
// template may set it too; the backend does not depend on it.
func buildGroupedHostRouteFragment(routes []config.Route, opensvcDNS string, numBE int) (fragmentKey, haproxyfragment string, err error) {
	if len(routes) == 0 {
		return "", "", errors.New("buildGroupedHostRouteFragment: no routes provided")
	}
	destPort := routes[0].DestinationPort
	backend := opensvcDNS + "_" + destPort
	fragmentKey = "haproxy.cfg.d/" + backend

	var frontendLines strings.Builder
	for _, r := range routes {
		cname := normalizeRouteCNAME(r.CName)
		fmt.Fprintf(&frontendLines, "    use_backend %s if { hdr(host) -i %s }\n", backend, cname)
	}

	haproxyfragment = fmt.Sprintf(`
frontend https
%s
backend %s
    cookie SERVER insert indirect nocache dynamic
    balance roundrobin
    dynamic-cookie-key mysecretphrase
    option http-server-close
    http-request set-header X-Forwarded-Proto https
    timeout connect 10s
    timeout server 5m
    timeout tunnel 1h
%s    server-template srv %d %s:%s resolvers cluster check init-addr none
`, frontendLines.String(), backend, routeHealthCheckLines(routes[0]), numBE, opensvcDNS, destPort)
	return fragmentKey, haproxyfragment, nil
}

// routeHealthCheckLines turns the route's monitor, when it has a path, into the gateway's
// own health check on the backend: an instance whose health path stops answering the
// expected status leaves the rotation instead of answering in turn with the healthy ones
// (the arbitrator instance cut from its store kept answering "looser" for 75 minutes
// behind an L4 check, #1929). No monitor, or no path: the L4 check as before.
func routeHealthCheckLines(r config.Route) string {
	if r.Monitor == nil {
		return ""
	}
	m := *r.Monitor
	m.Normalize()
	path := strings.TrimSpace(m.Path)
	if path == "" || path == "/" {
		return ""
	}
	if !healthCheckPathRe.MatchString(path) {
		return "" // a path that could carry a directive never reaches the gateway config
	}
	status := strings.TrimSpace(m.ExpectStatus)
	if status == "" {
		status = "200"
	}
	if !healthCheckStatusRe.MatchString(status) {
		return ""
	}
	return fmt.Sprintf("    option httpchk GET %s\n    http-check expect status %s\n", path, status)
}

// A health path is a plain URL path (no whitespace, no quotes), a status three digits.
var (
	healthCheckPathRe   = regexp.MustCompile(`^/[A-Za-z0-9._~%/?=&:-]*$`)
	healthCheckStatusRe = regexp.MustCompile(`^[1-5][0-9]{2}$`)
)

// buildRouteFragment generates the HAProxy config fragment and its gateway
// fragment key for the given route.  It does not perform DNS provisioning.
//
// For port routes the listener binds on cname:sourcePort so the gateway
// resolves the CNAME itself; repman does not need to know the VIP.
func buildRouteFragment(route config.Route, opensvcDNS string, numBE int) (fragmentKey, haproxyfragment string, err error) {
	routeName := buildRouteObjectName(route, opensvcDNS)
	fragmentKey = "haproxy.cfg.d/" + routeName

	switch route.Mode {
	case "port":
		frontend := routeName + "_frontend"
		backend := routeName + "_backend"
		if route.Protocol == "tcp" {
			haproxyfragment = fmt.Sprintf(`
frontend %s
    bind %s:%s
    mode tcp
    default_backend %s

backend %s
    mode tcp
    balance leastconn
    default-server inter 5s fastinter 2s downinter 10s fall 3 rise 2
    server-template srv %d %s:%s resolvers cluster check init-addr none
`, frontend, route.CName, route.SourcePort, backend, backend, numBE, opensvcDNS, route.DestinationPort)
		} else {
			haproxyfragment = fmt.Sprintf(`
frontend %s
    bind %s:%s
    mode http
    option forwardfor
    default_backend %s

backend %s
    mode http
    balance leastconn
    option http-server-close
    timeout connect 10s
    timeout server 5m
    timeout tunnel 1h
    default-server inter 5s fastinter 2s downinter 10s fall 3 rise 2
%s    server-template srv %d %s:%s resolvers cluster check init-addr none
`, frontend, route.CName, route.SourcePort, backend, backend, routeHealthCheckLines(route), numBE, opensvcDNS, route.DestinationPort)
		}
	default:
		return "", "", fmt.Errorf("buildRouteFragment: unsupported mode %q — host routes must use buildGroupedHostRouteFragment", route.Mode)
	}
	return fragmentKey, haproxyfragment, nil
}

func (cluster *Cluster) OpenSVCProvisionRoute(app *App) error {
	// Block publication for apps with a detected gateway conflict.  Conflicts are
	// set at startup and cleared when the route config is fixed and the conflict
	// check re-runs.  The rest of the cluster (monitoring, replication) is unaffected.
	if app.AppConfig != nil {
		if conflicted, reason := cluster.IsAppGatewayConflicted(app.AppConfig.AppHost, app.AppConfig.AppPort); conflicted {
			return fmt.Errorf("gateway routes for app %q are blocked: %s — fix route config and reload to clear", app.Name, reason)
		}
	}

	agents := app.GetAppAgents()
	svc := cluster.OpenSVCConnect()
	numBE := len(agents)
	if app.AppConfig != nil && app.AppConfig.ProvAppHATopology == "failover" {
		numBE = 1
	}
	if numBE < 1 {
		numBE = 1
	}

	gateways := cluster.Conf.GatewayServices() // #1873: fragments go to every gateway
	if len(gateways) == 0 {
		return fmt.Errorf("invalid Cloud18GatewayService format: %q", cluster.Conf.Cloud18GatewayService)
	}
	for _, gwRef := range gateways {
		if _, _, ok := config.GatewayServiceParts(gwRef); !ok {
			return fmt.Errorf("invalid Cloud18GatewayService format: %q", gwRef)
		}
	}
	opensvcDNS := app.Name + "." + cluster.Name + ".svc." + cluster.Conf.ProvOrchestratorCluster

	// Step 1: normalize then validate — fail closed before any OpenSVC write.
	app.AppConfig.Deployment.NormalizeRoutes()
	if err := app.AppConfig.Deployment.ValidateRoutes(); err != nil {
		return fmt.Errorf("route validation failed for app %s: %w", app.Name, err)
	}

	// Step 2: gateway-scoped conflict check.
	// Collect normalized route slices from every app in every cluster that
	// shares the same Cloud18GatewayService, excluding this app.
	// Cloud18GatewayService (namespace/type/service) uniquely identifies the
	// shared HAProxy instance regardless of DNS domain aliases.
	if cluster.Conf.PrimaryGatewayService() != "" {
		var externalRoutes [][]config.Route
		collectOthers := func(cl *Cluster) {
			if !cl.Conf.SharesGateway(cluster.Conf) {
				return
			}
			for _, other := range cl.GetAppsCopy() {
				if other == nil || other.AppConfig == nil {
					continue
				}
				if cl.Name == cluster.Name && other.Name == app.Name {
					continue
				}
				// Conflicted apps are blocked from publication and must not
				// be counted as owning gateway address space.
				if conflicted, _ := cl.IsAppGatewayConflicted(other.AppConfig.AppHost, other.AppConfig.AppPort); conflicted {
					continue
				}
				if normalized := config.NormalizedCopy(other.GetDeploymentRoutesSnapshot()); len(normalized) > 0 {
					externalRoutes = append(externalRoutes, normalized)
				}
			}
		}
		// Same-cluster other apps always contribute — they have equal priority.
		collectOthers(cluster)
		// Peer clusters: apply "first wins" — only collect routes from clusters
		// that appear BEFORE this cluster in clusterOrder.  Clusters appearing
		// later cannot preempt an earlier cluster's gateway-listener ownership.
		// Fall back to checking all peers if clusterOrder is not set.
		if len(cluster.clusterOrder) > 0 {
			for _, name := range cluster.clusterOrder {
				if name == cluster.Name {
					break
				}
				if peer, ok := cluster.clusterList[name]; ok {
					collectOthers(peer)
				}
			}
		} else {
			for _, cl := range cluster.clusterList {
				if cl != nil && cl.Name != cluster.Name {
					collectOthers(cl)
				}
			}
		}
		if err := config.CheckGatewayConflicts(app.AppConfig.Deployment.Routes, externalRoutes...); err != nil {
			return fmt.Errorf("gateway conflict for app %q: %w", app.Name, err)
		}
	}

	// Step 2.5: managed host-route DNS stale-record cleanup.
	//
	// Before writing new fragments we reconcile the DNS state so that renamed or
	// dropped managed host-route CNAMEs are removed from the DNS provider.
	//
	// State is persisted in a small JSON file in app.Datadir so that the set of
	// previously provisioned CNAMEs is known across restarts and non-API provision
	// paths (config file edits, reloads, etc.).
	{
		oldManagedCNAMEs, loadErr := loadProvisionedManagedCNAMEs(app)
		if loadErr != nil {
			return fmt.Errorf("cannot load managed CNAME state for app %s: %w — delete %s to reset", app.Name, loadErr, managedCNAMEsFile(app))
		}

		// Compute desired managed CNAMEs from current host routes.
		newManagedCNAMEs := make(map[string]struct{})
		for _, route := range app.AppConfig.Deployment.Routes {
			if route.Mode == "host" {
				if _, managed := cluster.ManagedHostCNAME(route.CName); managed {
					newManagedCNAMEs[strings.ToLower(strings.TrimRight(route.CName, "."))] = struct{}{}
				}
			}
		}

		persisted, reconcileErr := cluster.reconcileStaleManagedCNAMEs(app, oldManagedCNAMEs, newManagedCNAMEs)
		if reconcileErr != nil {
			return reconcileErr
		}

		if err := saveProvisionedManagedCNAMEs(app, persisted); err != nil {
			return fmt.Errorf("cannot save managed CNAME state for app %s: %w", app.Name, err)
		}
	}

	// Step 3: build the desired fragment set, provisioning DNS for host routes.
	desired := make(map[string]string) // fragmentKey → haproxyfragment

	// Group host routes by destination port so that multiple CNAMEs targeting
	// the same port share one fragment with multiple use_backend rules instead
	// of overwriting each other in the desired map.
	hostRoutesByPort := make(map[string][]config.Route)
	var hostPortOrder []string // preserve declaration order for deterministic output
	for _, route := range app.AppConfig.Deployment.Routes {
		if route.Mode == "host" || route.Mode == "" {
			if _, seen := hostRoutesByPort[route.DestinationPort]; !seen {
				hostPortOrder = append(hostPortOrder, route.DestinationPort)
			}
			hostRoutesByPort[route.DestinationPort] = append(hostRoutesByPort[route.DestinationPort], route)
		}
	}

	for _, destPort := range hostPortOrder {
		routes := hostRoutesByPort[destPort]
		for _, route := range routes {
			if err := cluster.provisionHostRouteDNS(route); err != nil {
				return fmt.Errorf("DNS provisioning failed for route %s (app %s): %w", route.CName, app.Name, err)
			}
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn,
			"app %s host routes on port %s: fragment adds use_backend rules to the shared 'frontend https' block; ensure the gateway base config defines that frontend or the HAProxy reload will fail",
			app.Name, destPort)
		key, frag, fragErr := buildGroupedHostRouteFragment(routes, opensvcDNS, numBE)
		if fragErr != nil {
			return fmt.Errorf("cannot build host route fragment for app %s port %s: %w", app.Name, destPort, fragErr)
		}
		desired[key] = frag
	}

	// Port routes are per-route (CName+port combo is already unique by validation).
	for _, route := range app.AppConfig.Deployment.Routes {
		if route.Mode == "port" {
			key, frag, fragErr := buildRouteFragment(route, opensvcDNS, numBE)
			if fragErr != nil {
				return fmt.Errorf("cannot build route fragment for app %s: %w", app.Name, fragErr)
			}
			desired[key] = frag
		}
	}

	// Step 4: list existing gateway fragments and delete stale or legacy ones.
	//
	// Two naming schemes may coexist after an upgrade:
	//   desired: haproxy.cfg.d/<opensvcDNS>_<route...>
	//   stale branch scheme: haproxy.cfg.d/repman_<cluster>_<app>_<routeToken>.cfg
	//
	// Both are discovered and removed if no longer in the desired set.
	ownerPrefix := appRouteFragmentPrefix(opensvcDNS)
	staleBranchPrefix := "haproxy.cfg.d/repman_" + cluster.Name + "_" + app.Name + "_"

	for _, gwRef := range gateways { // #1873: publish on every gateway
		gwNamespace, gwService, _ := config.GatewayServiceParts(gwRef)
		existingKeys, listErr := svc.ListConfigKeys(gwNamespace, gwService)
		if listErr != nil {
			return fmt.Errorf("cannot list gateway config keys for stale-fragment cleanup (app %s): %w", app.Name, listErr)
		}

		for _, key := range existingKeys {
			isOwned := strings.HasPrefix(key, ownerPrefix)
			isStaleBranch := strings.HasPrefix(key, staleBranchPrefix)
			if !isOwned && !isStaleBranch {
				continue
			}
			if isOwned {
				if _, stillWanted := desired[key]; stillWanted {
					continue
				}
			}
			// Branch-specific repman_ keys are always stale once we reconcile with
			// the restored origin/develop naming scheme.
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
				"Deleting stale route fragment key=%s (app %s)", key, app.Name)
			if delErr := svc.DeleteConfigKeyValue(gwNamespace, gwService, key); delErr != nil {
				return fmt.Errorf("failed to delete stale fragment key=%s (app %s): %w", key, app.Name, delErr)
			}
		}

		// Step 5: upsert desired fragments.
		for key, frag := range desired {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
				"Upserting route fragment key=%s (app %s)", key, app.Name)
			if err := svc.CreateConfigKeyValue(gwNamespace, gwService, key, frag); err != nil {
				return fmt.Errorf("failed to upsert fragment %s: %w", key, err)
			}
		}

		// Step 6: run mergecfg on all gateway nodes.
		nodes, err := svc.GetServiceNodeFromState(gwRef)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr,
				"Cannot find node of gateway service: %s", err)
			return err
		}

		var errtask ErrSlice
		for _, node := range nodes {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
				"Merging app route fragments for %s on host %s", app.GetId(), node)
			if err := svc.RunTask(cluster.Name, gwRef, node, "task#mergecfg", ""); err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr,
					"Cannot aggregate gateway fragments: %s", err)
				errtask = append(errtask, err)
			}
		}

		if len(errtask) > 0 {
			return ErrSlice(errtask)
		}
	}

	return nil
}

// provisionHostRouteDNS calls cloud18-domain-add-script with the full
// normalized FQDN.  The script is the authority on which domains it manages;
// repman does not restrict by suffix.  If no script is configured DNS is
// considered operator-managed and provisioning is skipped without error.
func (cluster *Cluster) provisionHostRouteDNS(route config.Route) error {
	cname := normalizeRouteCNAME(route.CName)
	if cname == "" {
		return fmt.Errorf("host route has an empty CNAME — set a valid hostname before provisioning")
	}
	if cluster.Conf.Cloud18DomainAddScript == "" {
		if _, managed := cluster.ManagedHostCNAME(cname); !managed {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
				"cloud18-domain-add-script not configured and CNAME %s is not in the managed suffix %s; DNS is operator-managed and collision prevention is the operator's responsibility", cname, cluster.Cloud18ManagedSuffix())
		}
		return nil
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"Provisioning DNS for CNAME %s via add script", cname)
	return cluster.BashScriptProvDNS(cname)
}

// managedCNAMEsFile returns the path of the per-app JSON file that records
// which managed host-route CNAMEs have been provisioned in the DNS provider.
// This allows reconcile to detect and clean up stale records when routes are
// dropped or renamed between runs.
func managedCNAMEsFile(app *App) string {
	return filepath.Join(app.Datadir, "managed_cnames.json")
}

// loadProvisionedManagedCNAMEs reads the persisted set of managed CNAMEs for
// the given app.  Returns an empty set when the file does not exist yet.
func loadProvisionedManagedCNAMEs(app *App) (map[string]struct{}, error) {
	data, err := os.ReadFile(managedCNAMEsFile(app))
	if os.IsNotExist(err) {
		return make(map[string]struct{}), nil
	}
	if err != nil {
		return nil, err
	}
	var list []string
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, err
	}
	set := make(map[string]struct{}, len(list))
	for _, c := range list {
		set[c] = struct{}{}
	}
	return set, nil
}

// saveProvisionedManagedCNAMEs writes the current managed CNAME set to disk
// atomically: write to a temp file in the same directory then rename so that
// a crash cannot leave an empty or partially-written file.
func saveProvisionedManagedCNAMEs(app *App, set map[string]struct{}) error {
	list := make([]string, 0, len(set))
	for c := range set {
		list = append(list, c)
	}
	data, err := json.Marshal(list)
	if err != nil {
		return err
	}
	dest := managedCNAMEsFile(app)
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".managed_cnames_*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if err := tmp.Chmod(0644); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, dest)
}

// reconcileStaleManagedCNAMEs computes the persisted managed CNAME set after
// attempting to remove stale entries (those in old but not in new).
//
// When stale entries exist and cloud18-domain-drop-script is not configured,
// cleanup is skipped with a warning and the stale entries are merged back into
// the returned persisted set so they can be cleaned later once a drop script is
// available.  This allows HAProxy fragment generation to continue even when the
// optional DNS cleanup cannot run.
func (cluster *Cluster) reconcileStaleManagedCNAMEs(
	app *App,
	oldManagedCNAMEs map[string]struct{},
	newManagedCNAMEs map[string]struct{},
) (persisted map[string]struct{}, err error) {
	// Collect stale entries: in old but not desired.
	var staleCNAMEs []string
	for cname := range oldManagedCNAMEs {
		if _, stillWanted := newManagedCNAMEs[cname]; !stillWanted {
			staleCNAMEs = append(staleCNAMEs, cname)
		}
	}

	// Start persisted set from the desired (new) set.
	persisted = make(map[string]struct{}, len(newManagedCNAMEs))
	for k := range newManagedCNAMEs {
		persisted[k] = struct{}{}
	}

	if len(staleCNAMEs) == 0 {
		return persisted, nil
	}

	if cluster.Conf.Cloud18DomainDropScript == "" {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
			"App %s has %d stale managed DNS record(s) %v but cloud18-domain-drop-script is not configured — "+
				"proceeding with route reconcile; stale entries retained in state for later cleanup",
			app.Name, len(staleCNAMEs), staleCNAMEs)
		// Retain stale entries so they are not forgotten and can be cleaned
		// once a drop script is configured.
		for k := range oldManagedCNAMEs {
			persisted[k] = struct{}{}
		}
		return persisted, nil
	}

	for _, fqdn := range staleCNAMEs {
		if _, managed := cluster.ManagedHostCNAME(fqdn); !managed {
			// The FQDN was recorded under a previous managed suffix (cluster
			// rename, domain/subdomain/zone config change, etc.).  Log a warning
			// and retain the entry rather than aborting the whole reconcile — a
			// drop-script call for an unrecognised zone would be worse than
			// leaving the entry for manual cleanup.
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
				"Stale CNAME %s (app %s) does not match the current managed suffix — skipping drop; retaining in state for manual cleanup",
				fqdn, app.Name)
			persisted[fqdn] = struct{}{}
			continue
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
			"Deleting stale managed DNS record %s (app %s)", fqdn, app.Name)
		if err := cluster.BashScriptDeprovDNS(fqdn); err != nil {
			return nil, fmt.Errorf("failed to delete stale managed DNS record %s (app %s): %w", fqdn, app.Name, err)
		}
	}

	return persisted, nil
}

type ErrSlice []error

func (e ErrSlice) Error() string {
	var buf bytes.Buffer
	for i, err := range e {
		if i > 0 {
			buf.WriteString("\n")
		}
		buf.WriteString(err.Error())
	}
	return buf.String()
}

// appSecretsEnvironment is an app container's secrets_environment: the app's own secrets,
// plus, for an app that is part of the database (prov-app-db-credentials, a ColumnStore PM,
// #2002), the cluster's database root password as the cluster's database servers get it
// (env/MYSQL_ROOT_PASSWORD, read by the MariaDB entrypoint).
func appSecretsEnvironment(app *App) string {
	s := app.GetOpenSVCDeploymentAppEnv(config.VariableTypeSecret)
	if app != nil && app.AppConfig != nil && app.AppConfig.ProvAppDbCredentials {
		s = strings.TrimSpace(s + " env/MYSQL_ROOT_PASSWORD")
	}
	return s
}

// openSVCResizeAppDisk moves each volume of the app that follows its disk to gb: env.size on the
// app's service (what volume#N declares, so a later provision agrees), then the om3 resize action
// on each volume object (openSVCResizeVolume, the database server path). A volume not made yet
// (the app not provisioned) is left to its provision. v3 only, not through the collector API.
func (cluster *Cluster) openSVCResizeAppDisk(app *App, gb int) (bool, error) {
	svc := cluster.OpenSVCConnect()
	if !svc.IsV3() || cluster.Conf.ProvOpensvcUseCollectorAPI {
		return false, nil
	}
	ns, _, _ := strings.Cut(app.ServiceName, "/")
	// the volumes made already: an app not provisioned yet (no service, no volume) takes its
	// declared disk at its provision, nothing to move
	var vols []string
	for _, v := range appDiskVolumes(app) {
		if _, err := svc.GetVolumeSizeV3(ns, v); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlInfo,
				"App %s: volume %s/vol/%s not readable (%s): left to its provision at the declared disk", app.Name, ns, v, err)
			continue
		}
		vols = append(vols, v)
	}
	if len(vols) == 0 {
		return false, nil
	}
	if _, _, _, err := cluster.openSVCWriteObjectKeywords(app.ServiceName, "env", map[string]string{"size": strconv.Itoa(gb) + "g"}); err != nil {
		return false, err
	}
	applied, above := true, false
	for _, v := range vols {
		ok, over, err := cluster.openSVCResizeVolume(svc, ns, v, gb, app.Name)
		if err != nil {
			return false, err
		}
		if over != 0 {
			above = true
		}
		applied = applied && ok
	}
	if above {
		return false, errAppDiskStaysAbove
	}
	return applied, nil
}
