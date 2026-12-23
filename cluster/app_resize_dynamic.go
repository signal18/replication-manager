// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Stephane Varoqui <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package cluster

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/config"
)

// App live resize (prov-app-dynamic-resource): an app follows a change of its plan
// (prov-app-memory, prov-app-cpu-cores, prov-app-units: the APU shape) live, through the
// path a database server follows a DBU change (ResizeDynamicResources):
//
//   - the container cap moves on the orchestrator through resourceResizer()
//     (ConfigResizeApp): on OpenSVC v3, pg_mem_limit and pg_cpu_quota of the service
//     DEFAULT section then a pg update on each node (openSVCApplyServicePGKeywords, the
//     primitive of the database resize). The cap lives on the om3 slice when
//     prov-db-docker-run-args-limit is off, as for a database; with it on, the docker
//     --memory/--cpus of run_args binds and only a reprovision moves it;
//   - the configuration follows: the app configurator (its monitor's type) renders its
//     files again from the new plan (appConfiguratorSizing) into APP_CONFIGURATOR_SCRIPT,
//     pushed by the update path of the app's keys (OpenSVCPushAppVariableMaps);
//   - the app reloads: task#reload runs the template's APP_RELOAD_COMMAND in the PID
//     namespace of container#app on each node (for PHP: re-run the configurator script
//     into the container, then USR2 to the php-fpm master; defined by the template).
//
// Anti-OOM order, as for a database: a grow moves the cap first and the configuration
// after; a shrink reloads the smaller configuration first and moves the cap after. A grow
// whose cap cannot move live keeps the configuration and arms the reprovision.

const (
	appReloadCommandVariable = "APP_RELOAD_COMMAND"
	appReloadTask            = "task#reload"
)

// ErrAppLiveResize: the last live resize of the app failed (APPERR011).
const ErrAppLiveResize = "APPERR011"

// AppLiveResizeEnabled: a plan change of this app is applied live. A monitored database
// server deployed as an app follows the database plan (prov-db-dynamic-resource) instead.
func (cluster *Cluster) AppLiveResizeEnabled(app *App) bool {
	return cluster.Conf.ProvAppDynamicResource && app != nil && app.AppConfig != nil &&
		!app.AppConfig.IsMonitorOnly() && cluster.engineServerOfApp(app) == nil
}

// appInstanceNodes are the nodes an instance of the app runs on: every agent of a flex
// app, the node a failover app was found on. A failover app whose node is not known yet
// gets all its agents with anyNode set: the one that runs it is enough.
func appInstanceNodes(app *App) (nodes []string, anyNode bool) {
	if app.AppConfig.ProvAppHATopology == "failover" {
		if agent := strings.TrimSpace(app.GetAgent()); agent != "" {
			return []string{agent}, false
		}
		return app.GetAppAgents(), true
	}
	return app.GetAppAgents(), false
}

// appOnNodes runs fn on each node: every node must succeed, or at least one when anyNode.
func appOnNodes(nodes []string, anyNode bool, fn func(node string) error) error {
	var errs []error
	for _, node := range nodes {
		if err := fn(node); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", node, err))
		}
	}
	if anyNode && len(errs) < len(nodes) {
		return nil
	}
	return errors.Join(errs...)
}

// appReloadSandboxCommand is the command of the reload task under a sandbox runtime: the
// template's APP_RELOAD_COMMAND, run only once the shell has checked it is inside the
// app's sandbox, never on the node. Under gVisor (runsc*) the kernel the shell reads is
// gVisor's (/proc/version "...-gvisor", the node's is not); under another runtime, the
// container files docker (/.dockerenv) and podman (/run/.containerenv) create, which the
// node does not have. Fixed text: the runtime name only picks one of the two. Neither
// " ;" nor " #" appear in it (the INI reader would take the rest as a comment).
func appReloadSandboxCommand(runtime string) string {
	if strings.HasPrefix(runtime, "runsc") {
		return `/bin/sh -c 'read -r k </proc/version;case "$k" in *gvisor*) eval "$` + appReloadCommandVariable +
			`";;*) echo "reload refused: not in the app sandbox" >&2;exit 1;;esac'`
	}
	return `/bin/sh -c 'if [ -e /.dockerenv ] || [ -e /run/.containerenv ];then eval "$` + appReloadCommandVariable +
		`";else echo "reload refused: not in the app container" >&2;exit 1;fi'`
}

// appReloadCommand is the template's reload command (deployment variable
// APP_RELOAD_COMMAND), "" when the app has none.
func appReloadCommand(app *App) string {
	if app == nil || app.AppConfig == nil || app.AppConfig.Deployment == nil {
		return ""
	}
	for _, v := range app.AppConfig.Deployment.Variables {
		if v.Name == appReloadCommandVariable && v.Type != config.VariableTypeSecret {
			return strings.TrimSpace(v.Value)
		}
	}
	return ""
}

// ErrAppNoReload: the app's template has no reload command (APP_RELOAD_COMMAND).
var ErrAppNoReload = errors.New("its template has no " + appReloadCommandVariable)

// ErrAppNoReloadTask: the app's service was written before its template had a reload command
// (update-opensvc-template or a reprovision adds its task#reload).
var ErrAppNoReloadTask = errors.New("its service has no " + appReloadTask + " yet (update-opensvc-template or a reprovision adds it)")

// AppCanReload: the app's template has a reload command (the menu's Reload is offered).
func AppCanReload(app *App) bool { return appReloadCommand(app) != "" }

// appCapInForce is the container cap the app's service runs under, as its definition on
// the orchestrator says (F5: observed, not remembered): memory in MB and cpu in om3 quota
// percent (pg_mem_limit / pg_cpu_quota of DEFAULT, or the docker --memory / --cpus of
// container#app run_args). A reprovision, a failed or partial resize, a restart of
// replication-manager all leave it right, since it is read, not tracked.
func (cluster *Cluster) appCapInForce(app *App) (memMB int, cpuPct int, ok bool) {
	if cluster.appCapOverride != nil {
		return cluster.appCapOverride(app)
	}
	memMB, cpuPct, err := cluster.serviceOrchestrator().ResourceCap(cluster.describeAppIdentity(app))
	if err != nil {
		return 0, 0, false
	}
	return memMB, cpuPct, true
}

// appResizeGrows decides the order of a live resize from the cap in force and the plan's
// keywords: the memory decides, the cpu when the memory is unchanged; ok=false when the
// cap in force cannot be read (the caller's guess is used then).
func (cluster *Cluster) appResizeGrows(app *App) (grow bool, ok bool) {
	curMem, curPct, ok := cluster.appCapInForce(app)
	if !ok {
		return false, false
	}
	kv := cluster.appPGKeywords(app)
	wantMem := 0
	if b, err := strconv.ParseInt(kv["pg_mem_limit"], 10, 64); err == nil {
		wantMem = int(b / (1024 * 1024))
	}
	wantPct, _ := strconv.Atoi(strings.TrimSuffix(kv["pg_cpu_quota"], "%"))
	if wantMem != curMem {
		return wantMem > curMem, true
	}
	return wantPct > curPct, true
}

// ResizeAppDynamicResources applies the app's current plan live (prov-app-dynamic-resource).
// Applies are serialized per app and coalesced by the caller (App.onAppResize). The
// direction is computed here, against the cap the app's service runs under
// (appCapInForce): a coalesced apply may carry several changes, and the anti-OOM order must
// follow what is really in place. grow is the caller's guess, used when the cap cannot be
// read.
func (cluster *Cluster) ResizeAppDynamicResources(app *App, grow bool) error {
	if !cluster.AppLiveResizeEnabled(app) {
		return nil
	}
	app.liveResizeMutex.Lock()
	defer app.liveResizeMutex.Unlock()
	app.liveResizePending.Store(false) // this run reads the plan in force now
	mem, cores := app.planSnapshot()
	if observed, ok := cluster.appResizeGrows(app); ok {
		grow = observed
	} else {
		// the cap in force cannot be read: the shrink order (configuration first). On a real
		// shrink it is the safe order; on a real grow the larger configuration runs under
		// the old cap until the cap moves a moment later. The opposite mistake (cap first
		// on a real shrink) would leave the larger configuration under a smaller cap.
		grow = false
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlInfo,
			"App %s: cap in force not readable on the orchestrator, applying in the shrink order (configuration first; a grow runs its configuration under the old cap until the cap moves)", app.Name)
	}
	dir := "shrink"
	if grow {
		dir = "grow"
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlInfo,
		"App %s: live resize (%s) to %sM / %s cores (prov-app-dynamic-resource)", app.Name, dir, mem, cores)

	var err error
	if !grow {
		// shrink: the smaller configuration first, the cap after
		if err = cluster.reloadAppConfiguration(app); err == nil {
			var applied bool
			if applied, err = cluster.resourceResizer().ConfigResizeApp(app, grow); err == nil && !applied {
				app.SetReprovCookie() // the cap moves at the reprovision
			}
		}
	} else {
		// grow: the cap first; the larger configuration only inside a cap that grew
		var applied bool
		if applied, err = cluster.resourceResizer().ConfigResizeApp(app, grow); err == nil {
			if applied {
				err = cluster.reloadAppConfiguration(app)
			} else {
				app.SetReprovCookie()
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlInfo,
					"App %s: no live cap on this orchestrator, the grow applies at the reprovision", app.Name)
			}
		}
	}
	if err != nil {
		// the plan is stored but not in force: the reprovision applies it, APPERR011 says why
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn, "App %s: live resize (%s) failed, the plan applies at the reprovision: %s", app.Name, dir, err)
		app.setLiveResizeError(err.Error())
		if !app.HasReprovCookie() {
			app.SetReprovCookie()
			app.liveResizeArmedReprov.Store(true) // after SetReprovCookie, which resets it
		}
		return err
	}
	if app.liveResizeArmedReprov.Load() {
		// the plan the failed apply left to the reprovision is in force now, and nothing
		// else armed the cookie since (SetReprovCookie / DelReprovisionCookie reset the flag)
		app.DelReprovisionCookie()
	}
	app.setLiveResizeError("")
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlInfo, "App %s: live resize (%s) done", app.Name, dir)
	return nil
}

// planSnapshot reads the app's memory and cores once, under the app lock.
func (app *App) planSnapshot() (mem, cores string) {
	if app.Mutex != nil {
		app.Lock()
		defer app.Unlock()
	}
	return app.AppConfig.ProvAppMem, app.AppConfig.ProvAppCpuCores
}

func (app *App) setLiveResizeError(msg string) {
	if app.Mutex != nil {
		app.Lock()
		defer app.Unlock()
	}
	app.LiveResizeError = msg
}

func (app *App) setServiceDefinitionError(msg string) {
	if app.Mutex != nil {
		app.Lock()
		defer app.Unlock()
	}
	app.ServiceDefinitionError = msg
}

func (app *App) getServiceDefinitionError() string {
	if app.Mutex != nil {
		app.Lock()
		defer app.Unlock()
	}
	return app.ServiceDefinitionError
}

func (app *App) getLiveResizeError() string {
	if app.Mutex != nil {
		app.Lock()
		defer app.Unlock()
	}
	return app.LiveResizeError
}

// onAppResize is called by the setters of the app's plan once the new values are stored.
// Live (prov-app-dynamic-resource): one apply runs, one waits and reads the plan in force
// when it starts, so a burst of changes never piles up goroutines. Otherwise the caller
// keeps the reprovision. Returns whether the change is applied live.
func (app *App) onAppResize(grow bool) bool {
	cluster := app.ClusterGroup
	if cluster == nil || !cluster.AppLiveResizeEnabled(app) {
		return false
	}
	if app.liveResizePending.Swap(true) {
		return true // an apply already waits: it will read this plan
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlErr, "App %s: live resize panicked: %v", app.Name, r)
			}
		}()
		cluster.ResizeAppDynamicResources(app, grow)
	}()
	return true
}

// appPlanGrows tells a grow from a shrink between two plans (memory MB, cores). The
// memory decides (it is the axis an out-of-order step kills with OOM); with the memory
// unchanged, the cores do.
func appPlanGrows(oldMem, newMem, oldCores, newCores string) bool {
	om, _ := config.ParseUnitMeasurementToInt("M,bytes", strings.TrimSpace(oldMem), false)
	nm, _ := config.ParseUnitMeasurementToInt("M,bytes", strings.TrimSpace(newMem), false)
	if nm != om {
		return nm > om
	}
	oc, _ := strconv.ParseFloat(strings.TrimSpace(oldCores), 64)
	nc, _ := strconv.ParseFloat(strings.TrimSpace(newCores), 64)
	return nc > oc
}

// applyResourceCap runs the cap armed at the app's start, through its backend
// (ApplyAppResourceCap): nothing on a backend without such a cap.
func (app *App) applyResourceCap() {
	if cluster := app.ClusterGroup; cluster != nil {
		cluster.serviceOrchestrator().ApplyResourceCap(cluster.describeAppIdentity(app))
	}
}

// appCapOnSlice: the app's container cap lives on the om3 PG slice (moved live), like a
// database server's when prov-db-docker-run-args-limit is off.
func (cluster *Cluster) appCapOnSlice(app *App) bool {
	return cluster.AppLiveResizeEnabled(app) && !cluster.Conf.ProvDBDockerRunArgsLimit
}

// appPGKeywords are the cgroup keywords of the app's plan: its memory, its cores in the
// om3 quota syntax on the node of its first agent (OpenSVCCPUQuotaKeyword).
func (cluster *Cluster) appPGKeywords(app *App) map[string]string {
	kv := map[string]string{}
	if memMB, err := config.ParseUnitMeasurementToInt("M,bytes,required", cluster.GetAppMemory(app.AppConfig), true); err == nil && memMB > 0 {
		kv["pg_mem_limit"] = strconv.FormatInt(int64(memMB)*1024*1024, 10)
	}
	if cores, err := strconv.ParseFloat(strings.TrimSpace(cluster.GetAppCores(app.AppConfig)), 64); err == nil && cores > 0 {
		node := ""
		if agents := app.GetAppAgents(); len(agents) > 0 {
			node = agents[0]
		}
		if q := OpenSVCCPUQuotaKeyword(cluster.cpuQuotaCoresOnNode(node, cores)); q != "" {
			kv["pg_cpu_quota"] = q
		}
	}
	return kv
}
