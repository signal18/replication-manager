// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/state"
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
	d := cluster.describeOpenSVCApp(app)
	d.App.Volumes = app.GetVolumes(true)
	return cluster.openSVCBackend().Unprovision(d, cluster.openSVCAppHandle(app))
}

func (cluster *Cluster) OpenSVCStopAppService(app *App, node string) error {
	if err := cluster.refuseMonitorOnlyApp(app); err != nil {
		return err
	}
	return cluster.openSVCBackend().Stop(cluster.describeOpenSVCApp(app), cluster.openSVCAppHandle(app), node)
}

func (cluster *Cluster) OpenSVCStartAppService(app *App, node string) error {
	if err := cluster.refuseMonitorOnlyApp(app); err != nil {
		return err
	}
	return cluster.openSVCBackend().Start(cluster.describeOpenSVCApp(app), cluster.openSVCAppHandle(app), node)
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
	// pushed in place, returned once the node loaded it; its volume objects follow the sizes it
	// declares (the backend's PushDefinition)
	d := cluster.describeOpenSVCApp(app)
	d.ServiceName, d.Placement.Agent = app.ServiceName, app.Agent // the object the template was rendered for
	return cluster.openSVCBackendWith(svc).PushDefinition(d, res, app.Name, app.GetId(), false,
		func() { app.TemplateMD5 = misc.GetMD5HashFromBytes(res) })
}

// OpenSVCRestartAppService restarts an app: on OpenSVC v3, its definition refreshed first (like
// the database rolling restart), then the instance on node when one is given (#2223), else every
// instance, which the orchestrator restarts one at a time.
func (cluster *Cluster) OpenSVCRestartAppService(app *App, node string, rid string) error {
	if err := cluster.refuseMonitorOnlyApp(app); err != nil {
		return err
	}
	if err := ValidateAppRestartRid(rid); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "App restart validation failed: %s", err)
		return err
	}
	b := cluster.openSVCBackend()
	if b.Svc.IsV3() {
		if err := cluster.OpenSVCUpdateAppTemplate(app); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "App %s restarts on its current definition, the refresh failed: %s", app.Name, err)
		}
	}
	return b.Restart(cluster.describeOpenSVCApp(app), cluster.openSVCAppHandle(app), node, rid)
}

func (cluster *Cluster) OpenSVCAbortAppService(app *App) error {
	if err := cluster.refuseMonitorOnlyApp(app); err != nil {
		return err
	}
	return cluster.openSVCBackend().Abort(cluster.describeOpenSVCApp(app))
}

func (cluster *Cluster) OpenSVCClearAppInstanceState(app *App, node string) error {
	if err := cluster.refuseMonitorOnlyApp(app); err != nil {
		return err
	}
	return cluster.openSVCBackend().ClearInstanceState(cluster.describeOpenSVCApp(app), node)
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

	// the creation waits out an orchestration in progress (the backend's CreateAndProvision)
	d := cluster.describeOpenSVCApp(app)
	d.ServiceName, d.Placement.Agent = app.ServiceName, app.Agent // the object the template was rendered for
	return cluster.openSVCBackendWith(svc).CreateAndProvision(d, res)
}

func (cluster *Cluster) OpenSVCProvisionAppService(app *App) error {
	svc := cluster.OpenSVCConnect()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlDbg, "Provisioning app %s on OpenSVC", app.GetId())
	agent, err := cluster.OpenSVCFoundAppAgent(app)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not find app agent:  %s ", err)
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlDbg, "Found app agent %s. Creating maps", agent.Node_name)

	// Database auto-create (#1870): the schema and the user exist before the service runs;
	// a refusal (foreign schema or user) aborts the provision.
	if err := cluster.ProvisionAppDatabase(app); err != nil {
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
			return err
		}
		if err = cluster.OpenSVCProvisionRoute(app); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr,
				"App %s service provisioned but route publication failed: %s — retry via update-routes when DNS and gateway are ready", app.GetId(), err)
		}
		// om3 applies the pg keywords on a pg update only: armed here like after a start,
		// or a new app runs uncapped until its first restart
		app.ArmOpenSVCPGCap()
		return nil
	}

	if err := validateAppVolumeSizes(app); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not provision app: %s", err)
		return err
	}

	err = cluster.OpenSVCCreateAppVariableMaps(agent.Node_name, app)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not create maps:  %s ", err)
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlDbg, "Getting app template %s for OpenSVC", app.GetId())

	res, err := cluster.OpenSVCGetAppTemplateV2(app)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not get app template:  %s ", err)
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
		return err
	}
	if err = cluster.OpenSVCProvisionRoute(app); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr,
			"App %s service provisioned but route publication failed: %s — retry via update-routes when DNS and gateway are ready", app.GetId(), err)
	}
	app.ArmOpenSVCPGCap()
	return nil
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
