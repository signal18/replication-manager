// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Stephane Varoqui <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package cluster

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/opensvc"
)

// appCookiePGCapPending: the app was (re)started with its cap on the om3 slice, which om3
// applies on a pg update only (project notes: nothing applies it at start); the next
// refresh that sees the app running runs it, as ArmOpenSVCPGCap does for a database server.
const appCookiePGCapPending = "pgcap"

// ArmOpenSVCPGCap marks the app for a pg update once it runs (no-op when its cap is a
// docker limit or outside OpenSVC v3).
func (app *App) ArmOpenSVCPGCap() {
	cluster := app.ClusterGroup
	if cluster == nil || cluster.GetOrchestrator() != config.ConstOrchestratorOpenSVC || cluster.Conf.ProvOpensvcUseCollectorAPI || !cluster.appCapOnSlice(app) {
		return
	}
	app.createCookie(appCookiePGCapPending)
}

// appPGCapMaxAttempts bounds the retries of the pg update after start (F4: nothing is
// retried to infinity): past it the cookie is dropped and APPERR011 says the cap is not on
// the slice until the next start or resize.
const appPGCapMaxAttempts = 5

// ApplyOpenSVCPGCapIfPending runs the armed pg update on the nodes of the app, off the
// refresh (one at a time), and keeps the cookie until they took it, at most
// appPGCapMaxAttempts times.
func (app *App) ApplyOpenSVCPGCapIfPending() {
	if !app.hasCookie(appCookiePGCapPending) || !app.pgCapInFlight.CompareAndSwap(false, true) {
		return
	}
	cluster := app.ClusterGroup
	go func() {
		defer app.pgCapInFlight.Store(false)
		defer func() {
			if r := recover(); r != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlErr, "App %s: pg update after start panicked: %v", app.Name, r)
			}
		}()
		svc := cluster.OpenSVCConnect()
		if !svc.IsV3() {
			app.delCookie(appCookiePGCapPending)
			return
		}
		nodes, anyNode := appInstanceNodes(app)
		err := appOnNodes(nodes, anyNode, func(node string) error { return svc.PGUpdateInstanceV3(node, app.ServiceName, "") })
		if err != nil {
			if n := app.pgCapAttempts.Add(1); n >= appPGCapMaxAttempts {
				app.pgCapAttempts.Store(0)
				app.delCookie(appCookiePGCapPending)
				app.setLiveResizeError(fmt.Sprintf("container cap not applied on the PG slice after start (%d attempts): %s", n, err))
				return
			}
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn, "App %s: pg update after start failed, retried next refresh: %s", app.Name, err)
			return
		}
		app.pgCapAttempts.Store(0)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlInfo,
			"App %s: container cap applied on the PG slice after start (om %s instance pg update)", app.Name, app.ServiceName)
		app.delCookie(appCookiePGCapPending)
	}()
}

// openSVCAddAppReloadSection adds task#reload to an app service whose template has a
// reload command (APP_RELOAD_COMMAND), run by a live resize with the app's keys of that
// moment as its environment (APP_CONFIGURATOR_SCRIPT, APP_RELOAD_COMMAND). Two forms:
//
//   - No sandbox runtime: a container of the app image, recreated at each run, in the PID
//     and network namespaces of the app, so it signals the app's processes.
//   - A sandbox runtime (prov-app-docker-runtime): the app's processes live in the
//     sandbox's own kernel, and no second container, sandboxed or not, can join that PID
//     namespace (in a gVisor task, /proc/1 is the task itself and the reload finds no
//     php-fpm). The task is a host task that runs the command IN container#app, through
//     the container's runtime (om3 task.host `container` keyword, an exec into the sandbox,
//     the environment read by the agent at the run). The command refuses to run anywhere
//     else (appReloadSandboxCommand): an agent that ignored the `container` keyword (om3
//     only warns on an unknown keyword) would run it on the node, where it exits 1.
func (cluster *Cluster) openSVCAddAppReloadSection(svcsection map[string]map[string]string, app *App) {
	if appReloadCommand(app) == "" || (cluster.Conf.ProvType != "docker" && cluster.Conf.ProvType != "podman") {
		return
	}
	// an invalid runtime stops the rendering in applyAppDockerRuntime
	// a trusted app (prov-app-docker-trusted) runs under the node's runtime: the docker task
	if runtime, err := cluster.appDockerRuntime(app); err == nil && runtime != "" {
		task := map[string]string{
			"type":                "host",
			"container":           "container#app",
			"configs_environment": app.GetOpenSVCDeploymentAppEnv(config.VariableTypeEnv),
			"command":             appReloadSandboxCommand(runtime),
		}
		if app.AppConfig.ProvAppHATopology == "failover" {
			task["shared"] = "true"
		}
		svcsection[appReloadTask] = task
		return
	}
	task := map[string]string{
		"type":                cluster.Conf.ProvType,
		"image":               "{env.app_img}",
		"netns":               "container#01",
		"pidns":               "container#app",
		"rm":                  "true",
		"entrypoint":          "/bin/sh",
		"configs_environment": app.GetOpenSVCDeploymentAppEnv(config.VariableTypeEnv),
		"command":             `-c 'eval "$` + appReloadCommandVariable + `"'`,
	}
	if app.AppConfig.ProvAppHATopology == "failover" {
		task["shared"] = "true"
	}
	svcsection[appReloadTask] = task
}

// openSVCResizeApp moves the app's container cap live: the pg keywords of its plan in the
// service DEFAULT section, then a pg update on each node (the database primitive). False
// with no error when no live path exists: OpenSVC v2, or the docker run_args cap binds.
func (cluster *Cluster) openSVCResizeApp(app *App) (bool, error) {
	svc := cluster.OpenSVCConnect()
	if !svc.IsV3() || cluster.Conf.ProvOpensvcUseCollectorAPI {
		return false, nil
	}
	if cluster.Conf.ProvDBDockerRunArgsLimit {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlInfo,
			"App %s: the container cap is the docker --memory/--cpus of run_args (prov-db-docker-run-args-limit), moved by the reprovision only", app.Name)
		return false, nil
	}
	kv := cluster.appPGKeywords(app)
	if len(kv) == 0 {
		return false, fmt.Errorf("no memory or cores in the plan of %s", app.Name)
	}
	nodes, anyNode := appInstanceNodes(app)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlInfo,
		"App %s: container cap pg_mem_limit=%s pg_cpu_quota=%s written to %s, applying with om %s instance pg update --node %s",
		app.Name, kv["pg_mem_limit"], kv["pg_cpu_quota"], app.ServiceName, app.ServiceName, strings.Join(nodes, ","))
	if !anyNode {
		if err := cluster.openSVCApplyServicePGKeywords(app.ServiceName, nodes, kv); err != nil {
			return false, err
		}
		return true, nil
	}
	// a failover app on an unknown node: the keywords once, the pg update where it runs
	ns, kind, svcname, err := cluster.openSVCWriteObjectKeywords(app.ServiceName, "DEFAULT", kv)
	if err != nil {
		return false, err
	}
	if err := appOnNodes(nodes, true, func(node string) error {
		return cluster.openSVCSettleAndPGUpdate(svc, ns, kind, svcname, node)
	}); err != nil {
		return false, err
	}
	return true, nil
}

// reloadAppConfiguration makes the running app take its new plan: the configurator files
// rendered again and pushed with the app's keys, then task#reload on each node once the
// node loaded the new keys.
func (cluster *Cluster) reloadAppConfiguration(app *App) error {
	// any configurator type, not only a database engine (isDatabaseEngineApp): a php app's
	// files follow its plan too
	hasConfigurator := app.ConfiguratorType() != ""
	if !hasConfigurator && appReloadCommand(app) == "" {
		return nil // nothing in the app follows its size
	}
	svc := cluster.OpenSVCConnect()
	nodes, anyNode := appInstanceNodes(app)
	if hasConfigurator {
		if err := cluster.OpenSVCPushAppVariableMaps(app); err != nil {
			return fmt.Errorf("configuration not pushed: %w", err)
		}
		if svc.IsV3() {
			if err := appOnNodes(nodes, anyNode, func(node string) error {
				return svc.WaitObjectConfigSettledV3(node, cluster.Name, "cfg", app.Name, openSVCConfigSettleTimeout)
			}); err != nil {
				return fmt.Errorf("configuration not loaded: %w", err)
			}
		}
	}
	if err := cluster.reloadAppTask(app); err != nil {
		if errors.Is(err, ErrAppNoReload) || errors.Is(err, ErrAppNoReloadTask) {
			// the new configuration applies at its next start
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn, "App %s: %s: the new configuration applies at its next start", app.Name, err)
			return nil
		}
		return err
	}
	return nil
}

// reloadAppTask runs the app's task#reload (its template's APP_RELOAD_COMMAND) on each node:
// the last step of a live resize (reloadAppConfiguration) and the operator's Reload
// (ReloadAppService). ErrAppNoReload, ErrAppNoReloadTask: nothing to run.
func (cluster *Cluster) reloadAppTask(app *App) error {
	if appReloadCommand(app) == "" {
		return ErrAppNoReload
	}
	svc := cluster.OpenSVCConnect()
	if !cluster.openSVCAppHasSection(svc, app, appReloadTask) {
		return ErrAppNoReloadTask
	}
	nodes, anyNode := appInstanceNodes(app)
	return appOnNodes(nodes, anyNode, func(node string) error {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlInfo,
			"App %s: reloading with om %s instance run --rid %s --node %s", app.Name, app.ServiceName, appReloadTask, node)
		return svc.RunTask(cluster.Name, app.ServiceName, node, appReloadTask, "")
	})
}

// openSVCAppHasSection tells whether the app's service definition on the orchestrator has
// the section (an app provisioned before the section existed has not).
func (cluster *Cluster) openSVCAppHasSection(svc opensvc.Collector, app *App, section string) bool {
	parts := strings.SplitN(app.ServiceName, "/", 3)
	if len(parts) != 3 || !svc.IsV3() {
		return true // nothing to check: let the run say
	}
	raw, err := svc.GetObjectConfigFileV3(parts[0], parts[1], parts[2])
	if err != nil {
		return true
	}
	return strings.Contains(string(raw), "["+section+"]")
}

// errAppCapNotRead: the cap in force of the app's service could not be read from its definition.
var errAppCapNotRead = errors.New("the cap in force of the app's service is not readable")

// openSVCAppResourceCap is the cap the app's service runs under as its definition on the v3
// agent says (appCapInForce, appCapFromDefinition).
func (cluster *Cluster) openSVCAppResourceCap(app *App) (memMB int, cpuPct int, err error) {
	parts := strings.SplitN(app.ServiceName, "/", 3)
	if cluster.Conf.ProvOpensvcUseCollectorAPI || len(parts) != 3 {
		return 0, 0, errAppCapNotRead
	}
	svc := cluster.OpenSVCConnect()
	if !svc.IsV3() {
		return 0, 0, errAppCapNotRead
	}
	raw, err := svc.GetObjectConfigFileV3(parts[0], parts[1], parts[2])
	if err != nil {
		return 0, 0, errAppCapNotRead
	}
	memMB, cpuPct, ok := appCapFromDefinition(string(raw))
	if !ok {
		return 0, 0, errAppCapNotRead
	}
	return memMB, cpuPct, nil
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

var (
	appRunArgsMemoryRe = regexp.MustCompile(`--memory=(\d+)m\b`)
	appRunArgsCPUsRe   = regexp.MustCompile(`--cpus=([0-9.]+)`)
)

// appCapFromDefinition reads the cap of an app service definition (see appCapInForce).
func appCapFromDefinition(raw string) (memMB int, cpuPct int, ok bool) {
	if v := openSVCConfigValue(raw, "DEFAULT", "pg_mem_limit"); v != "" {
		if b, err := strconv.ParseInt(v, 10, 64); err == nil {
			memMB = int(b / (1024 * 1024))
		}
	}
	if v := strings.TrimSuffix(openSVCConfigValue(raw, "DEFAULT", "pg_cpu_quota"), "%"); v != "" {
		cpuPct, _ = strconv.Atoi(v)
	}
	if memMB == 0 || cpuPct == 0 {
		runArgs := openSVCConfigValue(raw, "container#app", "run_args")
		if memMB == 0 {
			// rendered by OpenSVCGetAppContainerSection as --memory=<MB>m
			if m := appRunArgsMemoryRe.FindStringSubmatch(runArgs); m != nil {
				memMB, _ = strconv.Atoi(m[1])
			}
		}
		if cpuPct == 0 {
			if m := appRunArgsCPUsRe.FindStringSubmatch(runArgs); m != nil {
				if f, err := strconv.ParseFloat(m[1], 64); err == nil {
					cpuPct = int(f*100 + 0.5)
				}
			}
		}
	}
	return memMB, cpuPct, memMB > 0
}
