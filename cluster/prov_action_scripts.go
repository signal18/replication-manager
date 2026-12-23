// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"fmt"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/state"
)

// The client's pre and post scripts around every orchestrator action (F6): the one place they
// run. prov-<type>-<action>-pre-script runs before the action, prov-<type>-<action>-post-script
// after it (config/prov_action_scripts.go), the same for every backend. Two callers only:
// scriptedOrchestrator, the cluster's orchestrator as the accessors hand it out (each action
// method of DatabaseOrchestrator, ProxyOrchestrator, AppOrchestrator, HostOrchestrator that the
// common code runs on a service), and the five database actions of prov.go whose generic path
// lives in the cluster (restart, freeze, unfreeze, update-config, upgrade), so their scripts
// bracket the generic path too. Design: doc/implementation/cluster/PROV_ACTION_SCRIPTS.md.

// ErrProvActionCanceled: the action's pre-script failed, the action was not run.
var ErrProvActionCanceled = errors.New("canceled: its pre-script failed")

// provScriptFailurePolicy is what a failed script does, per phase: whether it cancels the action
// (a pre-script runs before it: canceled, nothing done; a post-script after it: never undone) and
// the state it opens. The default decided for the feature; one table to change it.
var provScriptFailurePolicy = map[string]struct {
	cancels bool
	state   string
}{
	config.ProvActionScriptPre:  {cancels: true, state: "ERR00153"},
	config.ProvActionScriptPost: {cancels: false, state: "WARN0393"},
}

// provAction is one action on one service, as its scripts see it.
type provAction struct {
	typ    string // config.ProvActionTypeDb, ...Proxy, ...App, ...Host
	action string // provision, stop... (config.ProvActionScriptActions)
	server *ServerMonitor
	proxy  DatabaseProxy
	app    *App
	node   string // app: the node of the instance, "" for every instance
	long   bool   // provision and unprovision: the whole prov-orchestrator-script-timeout
}

func dbProvAction(action string, server *ServerMonitor) provAction {
	return provAction{typ: config.ProvActionTypeDb, action: action, server: server, long: isLongProvAction(action)}
}

func proxyProvAction(action string, prx DatabaseProxy) provAction {
	return provAction{typ: config.ProvActionTypeProxy, action: action, proxy: prx, long: isLongProvAction(action)}
}

func appProvAction(action string, app *App, node string) provAction {
	return provAction{typ: config.ProvActionTypeApp, action: action, app: app, node: node, long: isLongProvAction(action)}
}

// hostProvAction is an action on the VM under a database server or a proxy.
func hostProvAction(action string, t HostTarget) provAction {
	return provAction{typ: config.ProvActionTypeHost, action: action, server: t.Server, proxy: t.Proxy, long: isLongProvAction(action)}
}

func isLongProvAction(action string) bool { return action == "provision" || action == "unprovision" }

// kind is the REPLICATION_MANAGER_KIND of the script contract (ORCHESTRATOR_INTERFACE.md 4.2).
func (a provAction) kind() string {
	switch a.typ {
	case config.ProvActionTypeDb:
		return "database"
	case config.ProvActionTypeHost:
		return "host"
	}
	return a.typ
}

// target names what the action acts on, as its states and logs name it.
func (a provAction) target() string {
	switch {
	case a.app != nil:
		return "app " + a.app.Name
	case a.server != nil:
		return a.server.URL
	case a.proxy != nil:
		return a.proxy.GetURL()
	}
	return ""
}

// serverURL attaches the state to the server or the proxy the action is on (none for an app).
func (a provAction) serverURL() string {
	if a.app != nil {
		return ""
	}
	return a.target()
}

// runProvAction runs act between the action's pre-script and post-script. A failed pre-script
// cancels the action (ErrProvActionCanceled, ERR00153); the post-script runs after the action
// whatever it returned (REPLICATION_MANAGER_ACTION_STATUS says which), and its failure opens
// WARN0393 without undoing anything (provScriptFailurePolicy). A backend without the action
// (ErrOrchestratorNotSupported) did nothing: no post-script. An empty key runs nothing (T14).
func (cluster *Cluster) runProvAction(a provAction, act func() error) error {
	if err := cluster.runProvActionScript(a, config.ProvActionScriptPre, nil); err != nil && provScriptFailurePolicy[config.ProvActionScriptPre].cancels {
		return fmt.Errorf("%s of %s %w: %s", a.action, a.target(), ErrProvActionCanceled, err)
	}
	err := act()
	if errors.Is(err, ErrOrchestratorNotSupported) {
		return err
	}
	if perr := cluster.runProvActionScript(a, config.ProvActionScriptPost, err); perr != nil && err == nil && provScriptFailurePolicy[config.ProvActionScriptPost].cancels {
		return perr
	}
	return err
}

// runProvActionScript runs the script of one phase of the action, if one is set. Its command line
// is logged (F11) with the secrets masked (F10), its output logged line by line, masked; it is
// bounded by prov-orchestrator-script-timeout (a third of it, the whole of it for provision and
// unprovision). A failure opens the phase's state on the target until the same script succeeds
// there, or its key is emptied.
func (cluster *Cluster) runProvActionScript(a provAction, phase string, actionErr error) error {
	key := config.ProvActionScriptKey(a.typ, a.action, phase)
	script := cluster.Conf.ProvActionScript(a.typ, a.action, phase)
	if script == "" {
		return nil
	}
	host, port, user, pass := a.endpoint(cluster)
	legacy := cluster.provScriptLegacyArgs(key)
	args := []string{host, port, user, cluster.Name}
	logged := args
	if legacy {
		if _, warned := cluster.provScriptLegacyWarned.LoadOrStore(key, true); !warned {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn,
				"%s is set under its former name %s: it gets the password on its command line; set %s and read REPLICATION_MANAGER_DB_PASSWORD or REPLICATION_MANAGER_PROXY_PASSWORD instead",
				key, strings.Join(config.ProvActionScriptLegacyKeysOf(key), ", "), key)
		}
		// a script set under its former name (prov-db-start-script...) keeps its arguments: the
		// password fourth, as it always had it. Masked in the log
		args = []string{host, port, user, pass, cluster.Name}
		logged = []string{host, port, user, "*****", cluster.Name}
	}
	env := cluster.provActionScriptEnv(a, phase, actionErr)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
		"%s for the %s of %s: %s %s", key, a.action, a.target(), script, strings.Join(quoteArgs(logged), " "))
	prefix := key + " " + a.target()
	res := runBoundedScript(cluster.scriptTimeout(a.long), script, args, env, nil,
		func(line string) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "%s: %s", prefix, line)
		},
		func(line string) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlDbg, "%s: %s", prefix, line)
		})
	fkey := a.target() + "@" + key
	if res.err == nil {
		cluster.provScriptFailures.Delete(fkey)
		return nil
	}
	exit := res.exit
	if res.timedOut {
		exit += ", prov-orchestrator-script-timeout"
	}
	last := res.lastErr
	if last == "" {
		last = scriptRedactor(env)(res.err.Error())
	}
	code := provScriptFailurePolicy[phase].state
	text := fmt.Sprintf(clusterError[code], key, a.action, a.target(), exit, last)
	level := config.LvlWarn
	if strings.HasPrefix(code, "ERR") {
		level = config.LvlErr
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, level, "%s", text)
	cluster.provScriptFailures.Store(fkey, provScriptFailure{key: key, action: a, st: state.State{ErrType: level, ErrKey: code, ErrDesc: text, ErrFrom: "PROV", ServerUrl: a.serverURL()}})
	cluster.CheckProvScriptFailures()
	return fmt.Errorf("%s (%s): %s", key, exit, last)
}

// endpoint is the host, port, user and password of the service the action is on: the server's
// database credential, the proxy's, none for an app or a host of its own.
func (a provAction) endpoint(cluster *Cluster) (host, port, user, pass string) {
	switch {
	case a.app != nil:
		return misc.Unbracket(a.app.Host), a.app.Port, "", ""
	case a.server != nil:
		return misc.Unbracket(a.server.Host), a.server.Port, cluster.GetDbUser(), cluster.GetDbPass()
	case a.proxy != nil:
		return misc.Unbracket(a.proxy.GetHost()), a.proxy.GetPort(), a.proxy.GetUser(), a.proxy.GetPass()
	}
	return "", "", "", ""
}

// provActionScriptEnv is a script's environment: GetExecEnv (the API URL and login, the cluster)
// and the variables of the script contract (ORCHESTRATOR_INTERFACE.md 4.2, the same names), the
// credentials there only, never on the command line (F10), plus the phase and, after the action,
// its result.
func (cluster *Cluster) provActionScriptEnv(a provAction, phase string, actionErr error) []string {
	orch := cluster.Orchestrator()
	host, port, user, pass := a.endpoint(cluster)
	env := append(cluster.GetExecEnv(),
		"REPLICATION_MANAGER_ORCHESTRATOR="+orch.Name(),
		"REPLICATION_MANAGER_ORCHESTRATOR_TYPE="+orch.Type(),
		"REPLICATION_MANAGER_ACTION="+a.action,
		"REPLICATION_MANAGER_KIND="+a.kind(),
		"REPLICATION_MANAGER_PHASE="+phase,
		"REPLICATION_MANAGER_SERVER_HOST="+host,
		"REPLICATION_MANAGER_SERVER_PORT="+port,
	)
	switch {
	case a.app != nil:
		env = append(env, "REPLICATION_MANAGER_SERVER_NAME="+a.app.Name, "REPLICATION_MANAGER_SERVER_ID="+a.app.Id,
			"REPLICATION_MANAGER_NODE="+a.node)
	case a.server != nil:
		env = append(env, "REPLICATION_MANAGER_SERVER_NAME="+a.server.Name, "REPLICATION_MANAGER_SERVER_ID="+a.server.Id,
			"REPLICATION_MANAGER_DB_USER="+user, "REPLICATION_MANAGER_DB_PASSWORD="+pass)
	case a.proxy != nil:
		env = append(env, "REPLICATION_MANAGER_SERVER_NAME="+a.proxy.GetName(), "REPLICATION_MANAGER_SERVER_ID="+a.proxy.GetId(),
			"REPLICATION_MANAGER_PROXY_USER="+user, "REPLICATION_MANAGER_PROXY_PASSWORD="+pass)
	}
	if phase == config.ProvActionScriptPost {
		status := "success"
		if actionErr != nil {
			status = "failure"
		}
		env = append(env, "REPLICATION_MANAGER_ACTION_STATUS="+status)
	}
	return env
}

// provScriptLegacyArgs: the script of key is set under one of its former names in the
// configuration files (the deprecated keys of the cluster or of [default]), so it gets the
// arguments it had: host port user password cluster.
func (cluster *Cluster) provScriptLegacyArgs(key string) bool {
	for _, legacy := range config.ProvActionScriptLegacyKeysOf(key) {
		if cluster.GetDeprecatedKeyMap()[legacy] || cluster.GetGlobalDeprecatedKeyMap()[legacy] {
			return true
		}
	}
	return false
}

// provScriptFailure is one failed script on one target: its state, and its key, so the state goes
// when the key is emptied (nothing is left to fix).
type provScriptFailure struct {
	key    string
	action provAction // its target: the entry goes with the server, proxy or app
	st     state.State
}

// provActionTargetPresent: the action's server, proxy or app is still one of the cluster's, by
// its stable identity (a server and a proxy by URL, as target() names them; an app by Id), never by
// pointer: a reload that rebuilds the objects keeps the failure open (F7: a state closes for a
// reason). A removed one takes its failure states with it: nothing kept forever (F4).
func (cluster *Cluster) provActionTargetPresent(a provAction) bool {
	switch {
	case a.app != nil:
		for _, app := range cluster.Apps {
			if app != nil && app.Id == a.app.Id {
				return true
			}
		}
	case a.server != nil:
		for _, s := range cluster.Servers {
			if s != nil && s.URL == a.server.URL {
				return true
			}
		}
	case a.proxy != nil:
		for _, p := range cluster.Proxies {
			if p != nil && p.GetURL() == a.proxy.GetURL() {
				return true
			}
		}
	}
	return false
}

// CheckProvScriptFailures opens, per tick, the state of each script that failed and has not
// succeeded since on the same target (ERR00153 a pre-script, WARN0393 a post-script); an entry
// whose key is now empty, or whose target left the cluster, is dropped.
func (cluster *Cluster) CheckProvScriptFailures() {
	cluster.provScriptFailures.Range(func(k, v interface{}) bool {
		f := v.(provScriptFailure)
		if strings.TrimSpace(derefString(cluster.Conf.ProvActionScriptField(f.key))) == "" || !cluster.provActionTargetPresent(f.action) {
			cluster.provScriptFailures.Delete(k)
			return true
		}
		if !strings.Contains(cluster.Conf.MonitorIgnoreErrors, f.st.ErrKey) {
			cluster.StateMachine.AddState(f.st.ErrKey+"@"+k.(string), f.st)
		}
		return true
	})
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// scriptedOrchestrator is an orchestrator with the client's pre and post scripts around each of
// its actions on a service: what the accessors (Orchestrator, orchestrator, serviceOrchestrator,
// proxyOrchestrator, proxyServiceOrchestrator) hand out, so every caller of an action gets the
// scripts, whatever the backend. Every other method is the backend's (embedded). The five database
// actions with a generic path in the cluster (restart, freeze, unfreeze, update-config, upgrade)
// pass through: prov.go runs their scripts around the generic path too.
type scriptedOrchestrator struct {
	Orchestrator
	cluster *Cluster
}

// withActionScripts wraps a backend once. A value, comparable: two wraps of the same backend are
// equal, as the backend itself was (cluster.orchestrator(server) == cluster.Orchestrator()).
func (cluster *Cluster) withActionScripts(o Orchestrator) Orchestrator {
	if o == nil {
		return nil
	}
	if _, ok := o.(scriptedOrchestrator); ok {
		return o
	}
	return scriptedOrchestrator{Orchestrator: o, cluster: cluster}
}

// unwrapOrchestrator is the backend under the scripts (a type check on the backend).
func unwrapOrchestrator(o Orchestrator) Orchestrator {
	if s, ok := o.(scriptedOrchestrator); ok {
		return s.Orchestrator
	}
	return o
}

func (o scriptedOrchestrator) ProvisionDatabaseService(server *ServerMonitor) error {
	return o.cluster.runProvAction(dbProvAction("provision", server), func() error { return o.Orchestrator.ProvisionDatabaseService(server) })
}

func (o scriptedOrchestrator) UnprovisionDatabaseService(server *ServerMonitor) error {
	return o.cluster.runProvAction(dbProvAction("unprovision", server), func() error { return o.Orchestrator.UnprovisionDatabaseService(server) })
}

func (o scriptedOrchestrator) StartDatabaseService(server *ServerMonitor) error {
	return o.cluster.runProvAction(dbProvAction("start", server), func() error { return o.Orchestrator.StartDatabaseService(server) })
}

func (o scriptedOrchestrator) StopDatabaseService(server *ServerMonitor) error {
	return o.cluster.runProvAction(dbProvAction("stop", server), func() error { return o.Orchestrator.StopDatabaseService(server) })
}

func (o scriptedOrchestrator) ProvisionProxyService(prx DatabaseProxy) error {
	return o.cluster.runProvAction(proxyProvAction("provision", prx), func() error { return o.Orchestrator.ProvisionProxyService(prx) })
}

func (o scriptedOrchestrator) UnprovisionProxyService(prx DatabaseProxy) error {
	return o.cluster.runProvAction(proxyProvAction("unprovision", prx), func() error { return o.Orchestrator.UnprovisionProxyService(prx) })
}

func (o scriptedOrchestrator) StartProxyService(prx DatabaseProxy) error {
	return o.cluster.runProvAction(proxyProvAction("start", prx), func() error { return o.Orchestrator.StartProxyService(prx) })
}

func (o scriptedOrchestrator) StopProxyService(prx DatabaseProxy) error {
	return o.cluster.runProvAction(proxyProvAction("stop", prx), func() error { return o.Orchestrator.StopProxyService(prx) })
}

func (o scriptedOrchestrator) ProvisionAppService(app *App) error {
	return o.cluster.runProvAction(appProvAction("provision", app, ""), func() error { return o.Orchestrator.ProvisionAppService(app) })
}

func (o scriptedOrchestrator) UnprovisionAppService(app *App) error {
	return o.cluster.runProvAction(appProvAction("unprovision", app, ""), func() error { return o.Orchestrator.UnprovisionAppService(app) })
}

func (o scriptedOrchestrator) StartAppService(app *App, node string) error {
	return o.cluster.runProvAction(appProvAction("start", app, node), func() error { return o.Orchestrator.StartAppService(app, node) })
}

func (o scriptedOrchestrator) StopAppService(app *App, node string) error {
	return o.cluster.runProvAction(appProvAction("stop", app, node), func() error { return o.Orchestrator.StopAppService(app, node) })
}

func (o scriptedOrchestrator) RestartAppService(app *App, node string, rid string) error {
	return o.cluster.runProvAction(appProvAction("restart", app, node), func() error { return o.Orchestrator.RestartAppService(app, node, rid) })
}

func (o scriptedOrchestrator) UpdateAppConfig(app *App) error {
	return o.cluster.runProvAction(appProvAction("update-config", app, ""), func() error { return o.Orchestrator.UpdateAppConfig(app) })
}

func (o scriptedOrchestrator) ReloadAppService(app *App) error {
	return o.cluster.runProvAction(appProvAction("reload", app, ""), func() error { return o.Orchestrator.ReloadAppService(app) })
}

func (o scriptedOrchestrator) ProvisionHost(t HostTarget) error {
	return o.cluster.runProvAction(hostProvAction("provision", t), func() error { return o.Orchestrator.ProvisionHost(t) })
}

func (o scriptedOrchestrator) UnprovisionHost(t HostTarget) error {
	return o.cluster.runProvAction(hostProvAction("unprovision", t), func() error { return o.Orchestrator.UnprovisionHost(t) })
}

func (o scriptedOrchestrator) StartHost(server *ServerMonitor) error {
	return o.cluster.runProvAction(hostProvAction("start", DatabaseHost(server)), func() error { return o.Orchestrator.StartHost(server) })
}

func (o scriptedOrchestrator) StopHost(server *ServerMonitor) error {
	return o.cluster.runProvAction(hostProvAction("stop", DatabaseHost(server)), func() error { return o.Orchestrator.StopHost(server) })
}

func (o scriptedOrchestrator) RebootHost(server *ServerMonitor) error {
	return o.cluster.runProvAction(hostProvAction("reboot", DatabaseHost(server)), func() error { return o.Orchestrator.RebootHost(server) })
}
