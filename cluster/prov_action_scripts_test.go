// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/sirupsen/logrus"
)

// scriptActionOrchestrator records each action it runs in the log the scripts write to, so one
// file holds the order: pre-script, action, post-script.
type scriptActionOrchestrator struct {
	unsupportedOrchestrator
	log  string
	mu   sync.Mutex
	fail error // returned by every action when set
	// failOn fails one action only; noRestart answers the restart not supported (the generic path)
	failOn    map[string]error
	noRestart bool
}

func newScriptActionOrchestrator(log string) *scriptActionOrchestrator {
	o := &scriptActionOrchestrator{log: log}
	o.unsupportedOrchestrator.orch = o
	return o
}

func (o *scriptActionOrchestrator) Name() string { return "scripttest" }
func (o *scriptActionOrchestrator) Type() string { return config.ConstOrchestratorOnPremise }
func (o *scriptActionOrchestrator) Traits() OrchestratorTraits {
	return OrchestratorTraits{UpgradesByScript: true}
}

func (o *scriptActionOrchestrator) act(name string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	f, err := os.OpenFile(o.log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	f.WriteString("action " + name + "\n")
	if err, ok := o.failOn[name]; ok {
		return err
	}
	return o.fail
}

func (o *scriptActionOrchestrator) ProvisionDatabaseService(*ServerMonitor) error {
	return o.act("provision")
}
func (o *scriptActionOrchestrator) UnprovisionDatabaseService(*ServerMonitor) error {
	return o.act("unprovision")
}
func (o *scriptActionOrchestrator) StartDatabaseService(*ServerMonitor) error { return o.act("start") }
func (o *scriptActionOrchestrator) StopDatabaseService(*ServerMonitor) error  { return o.act("stop") }
func (o *scriptActionOrchestrator) RestartDatabaseService(*ServerMonitor, string, string) error {
	if o.noRestart {
		return notSupported("restart", o)
	}
	return o.act("restart")
}
func (o *scriptActionOrchestrator) FreezeDatabaseService(*ServerMonitor) error {
	return o.act("freeze")
}
func (o *scriptActionOrchestrator) UnfreezeDatabaseService(*ServerMonitor) error {
	return o.act("unfreeze")
}
func (o *scriptActionOrchestrator) UpdateDatabaseServiceConfig(*ServerMonitor, bool) error {
	return o.act("update-config")
}
func (o *scriptActionOrchestrator) UpgradeDatabaseService(*ServerMonitor) error {
	return o.act("upgrade")
}
func (o *scriptActionOrchestrator) ArmDatabaseResourceCap(*ServerMonitor) error { return nil }
func (o *scriptActionOrchestrator) ProvisionProxyService(DatabaseProxy) error {
	return o.act("provision")
}
func (o *scriptActionOrchestrator) UnprovisionProxyService(DatabaseProxy) error {
	return o.act("unprovision")
}
func (o *scriptActionOrchestrator) StartProxyService(DatabaseProxy) error { return o.act("start") }
func (o *scriptActionOrchestrator) StopProxyService(DatabaseProxy) error  { return o.act("stop") }
func (o *scriptActionOrchestrator) ProvisionAppService(*App) error        { return o.act("provision") }
func (o *scriptActionOrchestrator) UnprovisionAppService(*App) error      { return o.act("unprovision") }
func (o *scriptActionOrchestrator) StartAppService(*App, string) error    { return o.act("start") }
func (o *scriptActionOrchestrator) StopAppService(*App, string) error     { return o.act("stop") }
func (o *scriptActionOrchestrator) RestartAppService(*App, string, string) error {
	return o.act("restart")
}
func (o *scriptActionOrchestrator) UpdateAppConfig(*App) error       { return o.act("update-config") }
func (o *scriptActionOrchestrator) ReloadAppService(*App) error      { return o.act("reload") }
func (o *scriptActionOrchestrator) ProvisionHost(HostTarget) error   { return o.act("provision") }
func (o *scriptActionOrchestrator) UnprovisionHost(HostTarget) error { return o.act("unprovision") }
func (o *scriptActionOrchestrator) StartHost(*ServerMonitor) error   { return o.act("start") }
func (o *scriptActionOrchestrator) StopHost(*ServerMonitor) error    { return o.act("stop") }
func (o *scriptActionOrchestrator) RebootHost(*ServerMonitor) error  { return o.act("reboot") }

// scriptTestProxy is the proxy of the tests: what the scripts read of it.
type scriptTestProxy struct {
	DatabaseProxy
}

func (p *scriptTestProxy) GetHost() string { return "prx1" }
func (p *scriptTestProxy) GetPort() string { return "6032" }
func (p *scriptTestProxy) GetUser() string { return "admin" }
func (p *scriptTestProxy) GetPass() string { return "proxySecret42" }
func (p *scriptTestProxy) GetURL() string  { return "prx1:6032" }
func (p *scriptTestProxy) GetName() string { return "prx1" }
func (p *scriptTestProxy) GetId() string   { return "p1" }
func (p *scriptTestProxy) GetType() string { return config.ConstProxySqlproxy }

type scriptTestEnv struct {
	cl     *Cluster
	server *ServerMonitor
	proxy  DatabaseProxy
	app    *App
	orch   *scriptActionOrchestrator
	dir    string
	log    string
	logs   *bytes.Buffer
}

// newScriptTestEnv is a cluster on the recording backend with every pre and post key set to one
// script, which appends "<phase> <action> <kind>" to the log and fails when its flag file exists
// (<dir>/fail-<phase>).
func newScriptTestEnv(t *testing.T) *scriptTestEnv {
	t.Helper()
	dir := t.TempDir()
	e := &scriptTestEnv{dir: dir, log: filepath.Join(dir, "order.log"), logs: &bytes.Buffer{}}
	script := filepath.Join(dir, "hook.sh")
	body := "#!/bin/sh\n" +
		"echo \"$REPLICATION_MANAGER_PHASE $REPLICATION_MANAGER_ACTION $REPLICATION_MANAGER_KIND\" >> " + e.log + "\n" +
		"echo \"$REPLICATION_MANAGER_PHASE $REPLICATION_MANAGER_ACTION $REPLICATION_MANAGER_ACTION_STATUS\" >> " + filepath.Join(dir, "status.log") + "\n" +
		"echo \"args $*\" > " + filepath.Join(dir, "args-$REPLICATION_MANAGER_PHASE") + "\n" +
		"env > " + filepath.Join(dir, "env-$REPLICATION_MANAGER_PHASE") + "\n" +
		"[ -f " + filepath.Join(dir, "fail-$REPLICATION_MANAGER_PHASE") + " ] && { echo \"broken with $REPLICATION_MANAGER_DB_PASSWORD\" >&2; exit 1; }\n" +
		"exit 0\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	logger := logrus.New()
	logger.SetOutput(e.logs)
	logger.SetLevel(logrus.DebugLevel)
	conf := &config.Config{ProvOrchestrator: "scripttest", WorkingDir: dir, Daemon: true, Verbose: true,
		LogLevel: 4, LogOrchestrator: true, LogOrchestratorLevel: 4, ProvOrchestratorScriptTimeout: 60}
	for _, k := range config.ProvActionScriptKeys() {
		*conf.ProvActionScriptField(k) = script
	}
	e.cl = &Cluster{Name: "scripts", Conf: conf, StateMachine: &state.StateMachine{}, Logrus: logger}
	e.cl.StateMachine.Init()
	e.orch = newScriptActionOrchestrator(e.log)
	e.cl.Orchestrators = map[string]Orchestrator{"scripttest": e.orch}
	conf.Secrets = config.NewSecrets(map[string]config.Secret{"db-servers-credential": {Value: "root:dbSecret42"}})
	e.server = &ServerMonitor{URL: "db1:3306", Host: "db1", Port: "3306", Name: "db1", Id: "db1id", ClusterGroup: e.cl, Datadir: dir}
	e.cl.Servers = serverList{e.server}
	e.proxy = &scriptTestProxy{}
	e.app = &App{Name: "app1", Id: "a1", Host: "app1", Port: "8080"}
	e.cl.Proxies = proxyList{e.proxy}
	e.cl.Apps = appList{e.app}
	return e
}

func (e *scriptTestEnv) lines(t *testing.T) []string {
	t.Helper()
	b, _ := os.ReadFile(e.log)
	os.Remove(e.log)
	s := strings.TrimSpace(string(b))
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// each action of every type, as the common code calls it
func (e *scriptTestEnv) actions() []struct {
	typ, action string
	run         func() error
} {
	cl, s, p, a := e.cl, e.server, e.proxy, e.app
	o := cl.Orchestrator()
	return []struct {
		typ, action string
		run         func() error
	}{
		{"db", "provision", func() error { return o.ProvisionDatabaseService(s) }},
		{"db", "unprovision", func() error { return o.UnprovisionDatabaseService(s) }},
		{"db", "start", func() error { return cl.StartDatabaseService(s) }},
		{"db", "stop", func() error { return cl.StopDatabaseService(s) }},
		{"db", "restart", func() error { return cl.RestartDatabaseService(s, "", "") }},
		{"db", "freeze", func() error { return cl.FreezeDatabaseService(s) }},
		{"db", "unfreeze", func() error { return cl.UnfreezeDatabaseService(s) }},
		{"db", "update-config", func() error { return cl.UpdateDatabaseServiceConfig(s, false) }},
		{"db", "upgrade", func() error { return cl.UpgradeDatabaseService(s) }},
		{"proxy", "provision", func() error { return o.ProvisionProxyService(p) }},
		{"proxy", "unprovision", func() error { return o.UnprovisionProxyService(p) }},
		{"proxy", "start", func() error { return o.StartProxyService(p) }},
		{"proxy", "stop", func() error { return o.StopProxyService(p) }},
		{"app", "provision", func() error { return o.ProvisionAppService(a) }},
		{"app", "unprovision", func() error { return o.UnprovisionAppService(a) }},
		{"app", "start", func() error { return o.StartAppService(a, "n1") }},
		{"app", "stop", func() error { return o.StopAppService(a, "n1") }},
		{"app", "restart", func() error { return o.RestartAppService(a, "n1", "") }},
		{"app", "update-config", func() error { return o.UpdateAppConfig(a) }},
		{"app", "reload", func() error { return o.ReloadAppService(a) }},
		{"host", "provision", func() error { return o.ProvisionHost(DatabaseHost(s)) }},
		{"host", "unprovision", func() error { return o.UnprovisionHost(ProxyHost(p)) }},
		{"host", "start", func() error { return o.StartHost(s) }},
		{"host", "stop", func() error { return o.StopHost(s) }},
		{"host", "reboot", func() error { return o.RebootHost(s) }},
	}
}

var scriptTestKinds = map[string]string{"db": "database", "proxy": "proxy", "app": "app", "host": "host"}

// Every action of config.ProvActionScriptActions runs its pre-script, then the action, then its
// post-script, through the cluster's orchestrator or the cluster's own function.
func TestProvActionScriptsRunAroundEveryAction(t *testing.T) {
	e := newScriptTestEnv(t)
	covered := map[string]bool{}
	for _, c := range e.actions() {
		if err := c.run(); err != nil {
			t.Fatalf("%s %s: %v", c.typ, c.action, err)
		}
		kind := scriptTestKinds[c.typ]
		want := []string{"pre " + c.action + " " + kind, "action " + c.action, "post " + c.action + " " + kind}
		if got := e.lines(t); strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("%s %s: order %q, want %q", c.typ, c.action, got, want)
		}
		covered[config.ProvActionScriptKey(c.typ, c.action, "pre")] = true
	}
	for _, t2 := range config.ProvActionScriptActions {
		for _, a := range t2.Actions {
			if !covered[config.ProvActionScriptKey(t2.Type, a, "pre")] {
				t.Errorf("action %s %s has keys and no test", t2.Type, a)
			}
		}
	}
}

// The accessors hand out the orchestrator with the scripts, once.
func TestOrchestratorAccessorsCarryScripts(t *testing.T) {
	e := newScriptTestEnv(t)
	for name, o := range map[string]Orchestrator{
		"Orchestrator": e.cl.Orchestrator(), "orchestrator": e.cl.orchestrator(e.server),
		"serviceOrchestrator": e.cl.serviceOrchestrator(), "proxyOrchestrator": e.cl.proxyOrchestrator(e.proxy),
		"proxyServiceOrchestrator": e.cl.proxyServiceOrchestrator(e.proxy),
	} {
		s, ok := o.(scriptedOrchestrator)
		if !ok {
			t.Fatalf("%s is a %T, want the scripted orchestrator", name, o)
		}
		if _, twice := s.Orchestrator.(scriptedOrchestrator); twice {
			t.Fatalf("%s wraps the scripts twice", name)
		}
	}
}

// A failed pre-script cancels the action (not run, ErrProvActionCanceled) and opens ERR00153,
// which closes once the script succeeds on the same server.
func TestProvActionPreScriptFailureCancels(t *testing.T) {
	e := newScriptTestEnv(t)
	os.WriteFile(filepath.Join(e.dir, "fail-pre"), nil, 0o644)
	err := e.cl.StopDatabaseService(e.server)
	if !errors.Is(err, ErrProvActionCanceled) {
		t.Fatalf("stop with a failing pre-script: %v, want ErrProvActionCanceled", err)
	}
	if got := e.lines(t); len(got) != 1 || got[0] != "pre stop database" {
		t.Fatalf("a canceled action ran %q", got)
	}
	if !e.cl.StateMachine.IsInState("ERR00153@db1:3306@prov-db-stop-pre-script") {
		t.Fatalf("no ERR00153 for the failed pre-script: %v", e.cl.StateMachine.GetStates())
	}
	if strings.Contains(e.logs.String(), "dbSecret42") {
		t.Fatal("the database password reached the log")
	}
	os.Remove(filepath.Join(e.dir, "fail-pre"))
	if err := e.cl.StopDatabaseService(e.server); err != nil {
		t.Fatal(err)
	}
	if _, open := e.cl.provScriptFailures.Load("db1:3306@prov-db-stop-pre-script"); open {
		t.Fatal("ERR00153 stays after the script succeeded")
	}
}

// A failed post-script opens WARN0393 and undoes nothing: the action stays done, its result
// returned; a failed action still gets its post-script, told so.
func TestProvActionPostScriptFailureKeepsAction(t *testing.T) {
	e := newScriptTestEnv(t)
	os.WriteFile(filepath.Join(e.dir, "fail-post"), nil, 0o644)
	if err := e.cl.Orchestrator().StartProxyService(e.proxy); err != nil {
		t.Fatalf("a failed post-script failed the action: %v", err)
	}
	if got := e.lines(t); len(got) != 3 || got[1] != "action start" {
		t.Fatalf("order %q", got)
	}
	f, ok := e.cl.provScriptFailures.Load("prx1:6032@prov-proxy-start-post-script")
	if !ok || f.(provScriptFailure).st.ErrKey != "WARN0393" {
		t.Fatalf("no WARN0393 for the failed post-script: %v", f)
	}
	os.Remove(filepath.Join(e.dir, "fail-post"))
	e.orch.fail = errors.New("backend down")
	if err := e.cl.Orchestrator().StopProxyService(e.proxy); err == nil || err.Error() != "backend down" {
		t.Fatalf("the action's error is not returned: %v", err)
	}
	env, _ := os.ReadFile(filepath.Join(e.dir, "env-post"))
	if !strings.Contains(string(env), "REPLICATION_MANAGER_ACTION_STATUS=failure") {
		t.Fatal("the post-script of a failed action is not told it failed")
	}
}

// An empty key runs nothing (T14); a failure state goes when its key is emptied.
func TestProvActionEmptyKeyRunsNothing(t *testing.T) {
	e := newScriptTestEnv(t)
	os.WriteFile(filepath.Join(e.dir, "fail-pre"), nil, 0o644)
	e.cl.StopDatabaseService(e.server)
	e.lines(t)
	for _, k := range config.ProvActionScriptKeys() {
		*e.cl.Conf.ProvActionScriptField(k) = ""
	}
	e.cl.CheckProvScriptFailures()
	if _, open := e.cl.provScriptFailures.Load("db1:3306@prov-db-stop-pre-script"); open {
		t.Fatal("the failure of an emptied key stays")
	}
	for _, c := range e.actions() {
		if err := c.run(); err != nil {
			t.Fatalf("%s %s: %v", c.typ, c.action, err)
		}
		if got := e.lines(t); len(got) != 1 || got[0] != "action "+c.action {
			t.Fatalf("%s %s without keys ran %q", c.typ, c.action, got)
		}
	}
}

// A backend without the action did nothing: no post-script.
func TestProvActionNotSupportedNoPostScript(t *testing.T) {
	e := newScriptTestEnv(t)
	e.orch.fail = notSupported("stop", e.orch)
	if err := e.cl.Orchestrator().StopProxyService(e.proxy); !errors.Is(err, ErrOrchestratorNotSupported) {
		t.Fatal(err)
	}
	if got := e.lines(t); len(got) != 2 {
		t.Fatalf("an action the backend does not have ran %q, want the pre-script and the call only", got)
	}
}

// The arguments are host port user cluster, the credentials in the environment only; the
// command line is logged, no secret in the log; a script set under a former name keeps the
// password fourth, masked in the log.
func TestProvActionScriptArgsEnvRedaction(t *testing.T) {
	e := newScriptTestEnv(t)
	if err := e.cl.StartDatabaseService(e.server); err != nil {
		t.Fatal(err)
	}
	args, _ := os.ReadFile(filepath.Join(e.dir, "args-pre"))
	if got := strings.TrimSpace(string(args)); got != "args db1 3306 root scripts" {
		t.Fatalf("arguments %q, want host port user cluster", got)
	}
	env, _ := os.ReadFile(filepath.Join(e.dir, "env-pre"))
	for _, v := range []string{"REPLICATION_MANAGER_ACTION=start", "REPLICATION_MANAGER_KIND=database", "REPLICATION_MANAGER_PHASE=pre",
		"REPLICATION_MANAGER_SERVER_HOST=db1", "REPLICATION_MANAGER_SERVER_PORT=3306", "REPLICATION_MANAGER_SERVER_NAME=db1",
		"REPLICATION_MANAGER_DB_USER=root", "REPLICATION_MANAGER_DB_PASSWORD=dbSecret42", "REPLICATION_MANAGER_CLUSTER_NAME=scripts",
		"REPLICATION_MANAGER_ORCHESTRATOR=scripttest"} {
		if !strings.Contains(string(env), v+"\n") {
			t.Errorf("environment without %s", v)
		}
	}
	if !strings.Contains(e.logs.String(), "prov-db-start-pre-script for the start of db1:3306:") {
		t.Fatalf("command line not logged: %s", e.logs.String())
	}

	// the legacy name: prov-db-start-script in the configuration file
	e.cl.SetDeprecatedKeys(map[string]map[string]bool{"scripts": {"prov-db-start-script": true}})
	os.WriteFile(filepath.Join(e.dir, "fail-post"), nil, 0o644)
	e.logs.Reset()
	if err := e.cl.StartDatabaseService(e.server); err != nil {
		t.Fatal(err)
	}
	args, _ = os.ReadFile(filepath.Join(e.dir, "args-post"))
	if got := strings.TrimSpace(string(args)); got != "args db1 3306 root dbSecret42 scripts" {
		t.Fatalf("legacy arguments %q, want host port user password cluster", got)
	}
	args, _ = os.ReadFile(filepath.Join(e.dir, "args-pre"))
	if got := strings.TrimSpace(string(args)); got != "args db1 3306 root scripts" {
		t.Fatalf("the pre-script (no former name) got %q", got)
	}
	if strings.Contains(e.logs.String(), "dbSecret42") {
		t.Fatalf("a secret reached the log: %s", e.logs.String())
	}
	if !strings.Contains(e.logs.String(), "db1 3306 root ***** scripts") {
		t.Fatalf("the legacy command line is not logged masked: %s", e.logs.String())
	}
	if f, ok := e.cl.provScriptFailures.Load("db1:3306@prov-db-start-post-script"); !ok || strings.Contains(f.(provScriptFailure).st.ErrDesc, "dbSecret42") {
		t.Fatalf("the state is missing or carries the secret: %v", f)
	}
}

// A failure state goes with its target: a server removed from the cluster takes it along (F4).
func TestProvActionFailureGoesWithItsTarget(t *testing.T) {
	e := newScriptTestEnv(t)
	os.WriteFile(filepath.Join(e.dir, "fail-pre"), nil, 0o644)
	e.cl.StopDatabaseService(e.server)
	if _, open := e.cl.provScriptFailures.Load("db1:3306@prov-db-stop-pre-script"); !open {
		t.Fatal("no failure recorded")
	}
	e.cl.Servers = serverList{}
	e.cl.CheckProvScriptFailures()
	if _, open := e.cl.provScriptFailures.Load("db1:3306@prov-db-stop-pre-script"); open {
		t.Fatal("the failure of a removed server stays")
	}
}

// A restart on a backend without its own runs the generic stop, wait, start inside its scripts;
// each post-script gets its own action's result: a failed stop is a failure for the stop's and
// the restart's post-scripts.
func TestProvActionNestedRestartStatus(t *testing.T) {
	e := newScriptTestEnv(t)
	e.orch.noRestart = true
	e.orch.failOn = map[string]error{"stop": errors.New("stop refused")}
	if err := e.cl.RestartDatabaseService(e.server, "", ""); err == nil {
		t.Fatal("a restart whose stop failed succeeded")
	}
	want := "pre restart database|pre stop database|action stop|post stop database|post restart database"
	if got := strings.Join(e.lines(t), "|"); got != want {
		t.Fatalf("order %q, want %q", got, want)
	}
	b, _ := os.ReadFile(filepath.Join(e.dir, "status.log"))
	var got []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		got = append(got, strings.TrimSpace(l))
	}
	wantStatus := "pre restart|pre stop|post stop failure|post restart failure"
	if strings.Join(got, "|") != wantStatus {
		t.Fatalf("statuses %q, want %q", got, wantStatus)
	}
}

// A reload that rebuilds the target with the same identity keeps its failure open: the state
// closes only when the script succeeds, its key is emptied or the target leaves (F7).
func TestProvActionFailureSurvivesRebuiltTarget(t *testing.T) {
	e := newScriptTestEnv(t)
	os.WriteFile(filepath.Join(e.dir, "fail-pre"), nil, 0o644)
	e.cl.StopDatabaseService(e.server)
	e.cl.Orchestrator().StopAppService(e.app, "")
	e.cl.Orchestrator().StopProxyService(e.proxy)
	e.cl.Servers = serverList{&ServerMonitor{URL: e.server.URL, Host: e.server.Host, Port: e.server.Port, ClusterGroup: e.cl}}
	e.cl.Apps = appList{&App{Name: e.app.Name, Id: e.app.Id}}
	e.cl.Proxies = proxyList{&scriptTestProxy{}}
	e.cl.CheckProvScriptFailures()
	for _, k := range []string{"db1:3306@prov-db-stop-pre-script", "app app1@prov-app-stop-pre-script", "prx1:6032@prov-proxy-stop-pre-script"} {
		if _, open := e.cl.provScriptFailures.Load(k); !open {
			t.Errorf("%s closed when its target was rebuilt with the same identity", k)
		}
		if !e.cl.StateMachine.IsInState("ERR00153@" + k) {
			t.Errorf("ERR00153@%s not open", k)
		}
	}
}
