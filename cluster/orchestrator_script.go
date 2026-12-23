// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"github.com/signal18/replication-manager/plugins/signature"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/state"
)

// scriptOrchestrator is the backend of the script contract (ORCHESTRATOR_INTERFACE.md section
// 4): every operation runs one executable,
//
//	<executable> <action> <kind> <host> <port> <cluster>
//
// with the REPLICATION_MANAGER_* environment (the secrets there only, never on the command
// line: F10), the service's JSON on stdin, and the exit code deciding: 0 done, 3 not supported
// (replication-manager takes its generic path: the on-premise one over SSH, the embedded
// onPremiseOrchestrator), anything else, or a kill at the timeout, a failure.
//
// The executable is the client's own for type script (prov-orchestrator-script, F6), or one
// delivered for a type whose implementation is commercial (openstack): its absence answers as
// an exit 3 for every action, so the cluster keeps the on-premise path and has no host facet.
type scriptOrchestrator struct {
	*onPremiseOrchestrator
	typ string
}

var _ Orchestrator = (*scriptOrchestrator)(nil)

func newScriptOrchestrator(cluster *Cluster, name string, typ string) *scriptOrchestrator {
	o := &scriptOrchestrator{onPremiseOrchestrator: newOnPremiseOrchestrator(cluster, name), typ: typ}
	o.onPremiseOrchestrator.unsupportedOrchestrator.orch = o
	return o
}

// DatabaseResizer is the on-premise resizer plus the live grow of the data volume by the
// executable (resize-data-volume).
func (o *scriptOrchestrator) DatabaseResizer() (ResourceResizer, error) {
	return contractResizer{scriptResizer{o.cluster}, o}, nil
}

// serviceBase: the generic path of an exit 3 is the on-premise backend (serviceOrchestrator).
func (o *scriptOrchestrator) serviceBase() Orchestrator { return o.onPremiseOrchestrator }

func (o *scriptOrchestrator) Name() string { return o.name }
func (o *scriptOrchestrator) Type() string { return o.typ }

// Traits are the on-premise ones (the generic path) plus the host facet: the executable may
// drive the machines (the seven host actions); an exit 3 there leaves the host alone.
func (o *scriptOrchestrator) Traits() OrchestratorTraits {
	t := o.onPremiseOrchestrator.Traits()
	t.HasHost = true
	return t
}

// The host actions of the contract, answered on stdout by a JSON object (HostAnswer).
const (
	scriptActionProvisionHost    = "provision-host"
	scriptActionUnprovisionHost  = "unprovision-host"
	scriptActionHostStatus       = "host-status"
	scriptActionHostStart        = "host-start"
	scriptActionHostStop         = "host-stop"
	scriptActionHostReboot       = "host-reboot"
	scriptActionResizeDataVolume = "resize-data-volume"
)

// hostActions are the contract's host actions, the only ones a delivered executable implements: it
// answers 3 to every other, left to replication-manager.
var hostActions = []string{scriptActionProvisionHost, scriptActionUnprovisionHost, scriptActionHostStatus,
	scriptActionHostStart, scriptActionHostStop, scriptActionHostReboot, scriptActionResizeDataVolume}

// scriptExitNotSupported is the exit code of an action the executable leaves to repman.
const scriptExitNotSupported = 3

// scriptStdoutMax bounds what is kept of an executable's standard output (F4): an answer is a
// JSON object or a few lines.
const scriptStdoutMax = 1 << 20

// HostAnswer is what an executable answers on stdout to a host action: the VM, its address,
// its data volume and its state. The fields an action has nothing to say about stay empty.
type HostAnswer struct {
	VMID             string `json:"vmid"`
	Node             string `json:"node"`    // the hypervisor node, the region: the first half of prov-db-host-vmids' node/vmid
	Address          string `json:"address"` // the guest's address, once it has one
	DataVolumeSerial string `json:"dataVolumeSerial"`
	DataVolumeSizeGB int    `json:"dataVolumeSizeGB"`
	State            string `json:"state"`  // running, stopped, paused, unknown
	Uptime           int64  `json:"uptime"` // seconds
}

// scriptCall is one run of the executable.
type scriptCall struct {
	action string
	kind   string // database, proxy, app, cluster
	host   string
	port   string
	server *ServerMonitor // the service of a database action: its JSON on stdin, its logs
	proxy  DatabaseProxy
	env    []string // the action's own REPLICATION_MANAGER_* additions
	long   bool     // provision, unprovision and the host creation get the whole timeout
}

// errScriptNotSupported is an exit 3: ErrOrchestratorNotSupported for the callers.
func (o *scriptOrchestrator) errScriptNotSupported(action string) error {
	return notSupported(action, o)
}

// errOrchestratorExecutableMissing: no executable to run (prov-orchestrator-script empty, the
// delivered orchestrator-<type> not installed). Any other error of executable() is an executable
// installed and refused (its signature, its wire, its licence), which opens ERR00149 (run).
var errOrchestratorExecutableMissing = errors.New("no orchestrator executable")

// executableMissing is the error of a missing executable: its message, and
// errors.Is(err, errOrchestratorExecutableMissing).
type executableMissing struct{ msg string }

func (e executableMissing) Error() string        { return e.msg }
func (e executableMissing) Is(target error) bool { return target == errOrchestratorExecutableMissing }

// executableFor is executable() for one action on a target. An executable installed and refused
// (its signature, its wire, its licence) is asked nothing. For a host action, the only ones a
// delivered executable implements, ERR00149 names the refusal on that target; any other action
// takes replication-manager's own path, as the delivered executables' exit 3 to it gives: nothing
// failed, no state. A refusal is the executable's, not the action's: the next call that finds the
// executable accepted (a build this replication-manager runs delivered) or gone closes every
// refusal of this orchestrator, whatever its action and target. A missing executable opens nothing
// (the feature unused: the callers say what it stops).
func (o *scriptOrchestrator) executableFor(action, target string, service bool) (string, error) {
	exe, err := o.executable()
	if err == nil || errors.Is(err, errOrchestratorExecutableMissing) {
		o.cluster.clearOrchestratorRefusals(o.name)
	} else if slices.Contains(hostActions, action) {
		o.cluster.setOrchestratorRefusal(o.name, target, action, fmt.Sprintf(clusterError["ERR00149"], o.name, action, target, "refused", err), service)
	}
	return exe, err
}

// executable is the program the contract runs: prov-orchestrator-script for type script, the
// delivered orchestrator-<type> otherwise; an error saying why there is none (every action then
// answers not supported).
func (o *scriptOrchestrator) executable() (string, error) {
	if o.typ == config.ConstOrchestratorScript {
		if p := strings.TrimSpace(o.cluster.Conf.ProvOrchestratorScript); p != "" {
			return p, nil
		}
		return "", executableMissing{"prov-orchestrator-script is empty"}
	}
	return o.cluster.deliveredOrchestratorExecutable(o.typ)
}

// deliveredOrchestratorExecutableHook replaces the lookup in the tests.
var deliveredOrchestratorExecutableHook func(cluster *Cluster, typ string) (string, error)

// deliveredOrchestratorExecutable is the delivered executable of a commercial orchestrator type
// (orchestrator-openstack, orchestrator-proxmox): found where the back office delivers the
// plugins (<WorkingDir>/plugins, then beside this binary), its signature checked, its contract
// version this replication-manager's (pluginsig.OrchestratorWireVersion), and started only with a
// licence of this instance (T34), as the commercial replication plugins. An executable of another
// wire is refused even where no public key is configured to verify signatures (its trailer read,
// not verified): it would not know what this contract sends, a proxy's VM at wire 2 among it.
func (cluster *Cluster) deliveredOrchestratorExecutable(typ string) (string, error) {
	if deliveredOrchestratorExecutableHook != nil {
		return deliveredOrchestratorExecutableHook(cluster, typ)
	}
	name := pluginsig.OrchestratorBinaryPrefix + typ
	bin := ""
	for _, d := range cluster.replPluginDirs() {
		p := filepath.Join(d, name)
		if info, err := os.Stat(p); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			bin = p
			break
		}
	}
	if bin == "" {
		return "", executableMissing{fmt.Sprintf("%s is a commercial orchestrator, not installed on this replication-manager: the back office delivers it with a Cloud18 licence of this instance", name)}
	}
	if meta, signed, err := pluginsig.ReadMeta(bin); err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	} else if signed && (meta.Family != pluginsig.FamilyOrchestrator || meta.Wire != pluginsig.OrchestratorWireVersion) {
		return "", fmt.Errorf("%s: %w: built for %s wire %d, this replication-manager speaks %s wire %d: the back office delivers the build of this release", name,
			pluginsig.ErrWrongWire, meta.Family, meta.Wire, pluginsig.FamilyOrchestrator, pluginsig.OrchestratorWireVersion)
	}
	if err := cluster.verifyPluginBinary(bin); err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	}
	if err := config.CommercialPluginsLicensed(time.Now()); err != nil {
		return "", fmt.Errorf("commercial orchestrator %s not started: %w", name, err)
	}
	return bin, nil
}

// scriptTimeout is prov-orchestrator-script-timeout for provision, unprovision and the host
// creation, a third of it for the other actions (section 4.1).
func (cluster *Cluster) scriptTimeout(long bool) time.Duration {
	t := cluster.Conf.ProvOrchestratorScriptTimeout
	if t <= 0 {
		t = 600
	}
	d := time.Duration(t) * time.Second
	if !long {
		d /= 3
	}
	return d
}

// scriptEnv is the environment of a run: GetExecEnv (the API URL and login, the cluster),
// the contract's variables (its wire version among them, which an executable of another wire
// refuses, as the replication plugins refuse theirs), the action's, the keys the orchestrator's
// type owns (its API endpoint and credentials, decrypted: in the environment only, F10), then the
// prov-orchestrator-script-env pairs.
func (o *scriptOrchestrator) scriptEnv(c scriptCall) []string {
	cluster := o.cluster
	env := cluster.GetExecEnv()
	env = append(env,
		"REPLICATION_MANAGER_ORCHESTRATOR="+o.name,
		"REPLICATION_MANAGER_ORCHESTRATOR_TYPE="+o.typ,
		"REPLICATION_MANAGER_ORCHESTRATOR_WIRE_VERSION="+strconv.Itoa(pluginsig.OrchestratorWireVersion),
		"REPLICATION_MANAGER_ACTION="+c.action,
		"REPLICATION_MANAGER_KIND="+c.kind,
		"REPLICATION_MANAGER_SERVER_HOST="+c.host,
		"REPLICATION_MANAGER_SERVER_PORT="+c.port,
	)
	if s := c.server; s != nil {
		env = append(env,
			"REPLICATION_MANAGER_SERVER_NAME="+s.Name,
			"REPLICATION_MANAGER_SERVER_ID="+s.Id,
			"REPLICATION_MANAGER_DB_USER="+s.User,
			"REPLICATION_MANAGER_DB_PASSWORD="+s.Pass,
		)
	}
	if p := c.proxy; p != nil {
		env = append(env,
			"REPLICATION_MANAGER_SERVER_NAME="+p.GetName(),
			"REPLICATION_MANAGER_SERVER_ID="+p.GetId(),
			"REPLICATION_MANAGER_PROXY_USER="+p.GetUser(),
			"REPLICATION_MANAGER_PROXY_PASSWORD="+p.GetPass(),
		)
	}
	env = append(env, c.env...)
	env = append(env, o.ownKeysEnv()...)
	for _, pair := range strings.Split(cluster.Conf.ProvOrchestratorScriptEnv, ",") {
		if pair = strings.TrimSpace(pair); strings.Contains(pair, "=") {
			env = append(env, pair)
		}
	}
	return env
}

// ownKeysEnv exports the settings only this type carries (the Proxmox or OpenStack API and
// credentials) as REPLICATION_MANAGER_<KEY>: from the cluster's block, or from its flat keys.
func (o *scriptOrchestrator) ownKeysEnv() []string {
	conf := o.cluster.Conf
	block := conf.OrchestratorBlock()
	flat := conf.SynthesizedOrchestratorConfig()
	var env []string
	for _, k := range config.OrchestratorOwnKeys(o.typ) {
		var v string
		if block != nil {
			v = conf.OrchestratorBlockValue(block, k)
		} else {
			v = conf.OrchestratorBlockValue(&flat, k)
		}
		env = append(env, "REPLICATION_MANAGER_"+strings.ToUpper(strings.ReplaceAll(k, "-", "_"))+"="+v)
	}
	return env
}

// scriptStdin is the service's JSON as the API serves it (the password fields are json:"-":
// absent, F10); for the cluster kind its name and orchestrator.
func (o *scriptOrchestrator) scriptStdin(c scriptCall) []byte {
	var v interface{}
	switch {
	case c.server != nil:
		v = c.server
	case c.proxy != nil:
		v = c.proxy
	default:
		v = map[string]string{"name": o.cluster.Name, "orchestrator": o.name, "orchestratorType": o.typ}
	}
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("{}")
	}
	return b
}

// run runs one action: the command line logged first (F11: it carries no secret), stdout kept
// (bounded) and logged at DEBUG, stderr logged at WARNING, both attributed to the server when
// there is one. An exit 3 is ErrOrchestratorNotSupported; another failure carries the action,
// the host and the last stderr line.
func (o *scriptOrchestrator) run(c scriptCall) ([]byte, error) {
	cluster := o.cluster
	exe, xerr := o.executableFor(c.action, c.target(cluster), c.server != nil || c.proxy != nil)
	if xerr != nil {
		return nil, fmt.Errorf("%w: %s", o.errScriptNotSupported(c.action), xerr)
	}
	args := []string{c.action, c.kind, c.host, c.port, cluster.Name}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
		"Orchestrator %s: %s %s", o.name, exe, strings.Join(quoteArgs(args), " "))
	res := runBoundedScript(cluster.scriptTimeout(c.long), exe, args, o.scriptEnv(c), o.scriptStdin(c),
		func(line string) { o.log(c, config.LvlWarn, line) }, func(line string) { o.log(c, config.LvlDbg, line) })
	target := c.target(cluster)
	err := res.err
	if err == nil {
		cluster.clearOrchestratorFailure(target, c.action)
		return res.stdout, nil
	}
	exit := res.exit
	if res.timedOut {
		exit += ", prov-orchestrator-script-timeout"
	}
	if !res.timedOut && res.exitCode == scriptExitNotSupported {
		return res.stdout, o.errScriptNotSupported(c.action)
	}
	lastErr := res.lastErr
	if lastErr == "" {
		lastErr = err.Error()
	}
	cluster.setOrchestratorFailure(target, c.action, fmt.Sprintf(clusterError["ERR00149"], o.name, c.action, target, exit, lastErr), c.server != nil || c.proxy != nil)
	return res.stdout, fmt.Errorf("orchestrator %s: %s of %s failed (%s): %s", o.name, c.action, target, exit, lastErr)
}

// target is what an action acts on, as the state names it: the server, the proxy, the cluster.
func (c scriptCall) target(cluster *Cluster) string {
	switch {
	case c.server != nil:
		return c.server.URL
	case c.proxy != nil:
		return c.proxy.GetURL()
	}
	return cluster.Name
}

// scriptRedactor masks, in a line of the executable's output, every secret its environment
// carries (F10): the database and proxy passwords, the API password, and every setting of a
// block tagged secret:"true" (config.IsOrchestratorBlockSecret, whatever its name ends with), the
// one list the encryption and the API masking read too. A value under 4 characters is not
// masked (it would mask every occurrence of a short word); the pairs of
// prov-orchestrator-script-env are never a secret (design 4.1).
func scriptRedactor(env []string) func(string) string {
	var secrets []string
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || len(v) < 4 || !strings.HasPrefix(k, "REPLICATION_MANAGER_") {
			continue
		}
		setting := strings.ToLower(strings.ReplaceAll(strings.TrimPrefix(k, "REPLICATION_MANAGER_"), "_", "-"))
		if strings.HasSuffix(k, "_PASSWORD") || strings.HasSuffix(k, "_TOKEN") || strings.HasSuffix(k, "_CREDENTIAL") ||
			strings.HasSuffix(k, "_SECRET") || config.IsOrchestratorBlockSecret(setting) {
			secrets = append(secrets, v)
		}
	}
	return func(line string) string {
		for _, s := range secrets {
			line = strings.ReplaceAll(line, s, "*****")
		}
		return line
	}
}

// setOrchestratorFailure records the failure of action on target: ERR00149 stays open, at the
// server's level for a service, the cluster's otherwise, until the same action succeeds on it
// (CheckOrchestratorFailures, per tick).
func (cluster *Cluster) setOrchestratorFailure(target, action, text string, service bool) {
	cluster.storeOrchestratorFailure(target+"@"+action, target, text, service)
}

// orchestratorRefusalKey prefixes the entries of orchestratorFailures that record a refused
// executable (setOrchestratorRefusal), followed by the orchestrator's name.
const orchestratorRefusalKey = "refused:"

// setOrchestratorRefusal records that the executable of orchestrator was refused for action on
// target: ERR00149, as a failure, until the executable is no longer refused
// (clearOrchestratorRefusals), whatever action then runs.
func (cluster *Cluster) setOrchestratorRefusal(orchestrator, target, action, text string, service bool) {
	cluster.storeOrchestratorFailure(orchestratorRefusalKey+orchestrator+":"+target+"@"+action, target, text, service)
}

// clearOrchestratorRefusals: the executable of orchestrator is accepted, or gone: each of its
// refusals closes at the next tick.
func (cluster *Cluster) clearOrchestratorRefusals(orchestrator string) {
	prefix := orchestratorRefusalKey + orchestrator + ":"
	cluster.orchestratorFailures.Range(func(k, _ interface{}) bool {
		if strings.HasPrefix(k.(string), prefix) {
			cluster.orchestratorFailures.Delete(k)
		}
		return true
	})
}

func (cluster *Cluster) storeOrchestratorFailure(key, target, text string, service bool) {
	url := ""
	if service {
		url = target
	}
	cluster.orchestratorFailures.Store(key, state.State{ErrType: config.LvlErr, ErrKey: "ERR00149", ErrDesc: text, ErrFrom: "PROV", ServerUrl: url})
	cluster.CheckOrchestratorFailures()
}

// clearOrchestratorFailure: action succeeded on target, its ERR00149 closes at the next tick.
func (cluster *Cluster) clearOrchestratorFailure(target, action string) {
	cluster.orchestratorFailures.Delete(target + "@" + action)
}

// CheckOrchestratorFailures opens ERR00149 for each orchestrator action that failed and has not
// succeeded since. The entries are one per target and action: bounded by the cluster's services.
func (cluster *Cluster) CheckOrchestratorFailures() {
	if strings.Contains(cluster.Conf.MonitorIgnoreErrors, "ERR00149") {
		return
	}
	cluster.orchestratorFailures.Range(func(k, v interface{}) bool {
		cluster.StateMachine.AddState("ERR00149@"+k.(string), v.(state.State))
		return true
	})
}

// log writes one output line of a run, the server's when there is one.
func (o *scriptOrchestrator) log(c scriptCall, level string, line string) {
	prefix := "Orchestrator " + o.name + " " + c.action
	if c.host != "" {
		prefix += " " + c.host
	}
	o.cluster.LogModulePrintf(o.cluster.Conf.Verbose, config.ConstLogModOrchestrator, level, "%s: %s", prefix, line)
}

// quoteArgs quotes the empty arguments of the logged command line, so it reproduces the call.
func quoteArgs(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		if a == "" || strings.ContainsAny(a, " \t'\"") {
			out[i] = strconv.Quote(a)
		} else {
			out[i] = a
		}
	}
	return out
}

func (o *scriptOrchestrator) dbCall(action string, server *ServerMonitor, env ...string) scriptCall {
	return scriptCall{action: action, kind: "database", host: misc.Unbracket(server.Host), port: server.Port, server: server, env: env}
}

func (o *scriptOrchestrator) proxyCall(action string, prx DatabaseProxy) scriptCall {
	return scriptCall{action: action, kind: "proxy", host: misc.Unbracket(prx.GetHost()), port: prx.GetPort(), proxy: prx}
}

// orGeneric runs the action and, on an exit 3, the generic path.
func (o *scriptOrchestrator) orGeneric(c scriptCall, generic func() error) error {
	_, err := o.run(c)
	if errors.Is(err, ErrOrchestratorNotSupported) {
		return generic()
	}
	return err
}

// Check runs the check action; an exit 3 is the on-premise check (the hosts answer on SSH).
func (o *scriptOrchestrator) Check() error {
	return o.orGeneric(scriptCall{action: "check", kind: "cluster"}, o.onPremiseOrchestrator.Check)
}

// Nodes are the nodes action's JSON array; an exit 3 is the on-premise list.
func (o *scriptOrchestrator) Nodes() ([]Agent, error) {
	out, err := o.run(scriptCall{action: "nodes", kind: "cluster"})
	if errors.Is(err, ErrOrchestratorNotSupported) {
		return o.onPremiseOrchestrator.Nodes()
	}
	if err != nil {
		return nil, err
	}
	var agents []Agent
	if err := json.Unmarshal(bytes.TrimSpace(out), &agents); err != nil {
		return nil, fmt.Errorf("orchestrator %s: nodes answered no JSON array of nodes: %w", o.name, err)
	}
	return agents, nil
}

// The Service of the script contract: the executable answers each action of a database, a
// proxy or the host (KindHost) under one; an exit 3 leaves it to the on-premise generic path
// (orGeneric) where the action has one. Each method resolves the description to its service
// (serviceOf) and runs what the per-kind method of the same action ran.

func (o *scriptOrchestrator) Provision(d ServiceDescription) error {
	ref := o.cluster.serviceOf(d)
	switch d.Kind {
	case orchestrators.KindDatabase:
		c := o.dbCall("provision", ref.server)
		c.long = true
		return o.orGeneric(c, func() error { return o.onPremiseOrchestrator.Provision(d) })
	case orchestrators.KindProxy:
		c := o.proxyCall("provision", ref.proxy)
		c.long = true
		return o.orGeneric(c, func() error { return o.onPremiseOrchestrator.Provision(d) })
	case orchestrators.KindHost:
		return o.provisionHost(ref.host())
	}
	return o.onPremiseOrchestrator.Provision(d)
}

func (o *scriptOrchestrator) Unprovision(d ServiceDescription) error {
	ref := o.cluster.serviceOf(d)
	switch d.Kind {
	case orchestrators.KindDatabase:
		c := o.dbCall("unprovision", ref.server)
		c.long = true
		return o.orGeneric(c, func() error { return o.onPremiseOrchestrator.Unprovision(d) })
	case orchestrators.KindProxy:
		c := o.proxyCall("unprovision", ref.proxy)
		c.long = true
		return o.orGeneric(c, func() error { return o.onPremiseOrchestrator.Unprovision(d) })
	case orchestrators.KindHost:
		return o.cluster.unprovisionHostThroughContract(o, ref.host())
	}
	return o.onPremiseOrchestrator.Unprovision(d)
}

func (o *scriptOrchestrator) Start(d ServiceDescription, node string) error {
	ref := o.cluster.serviceOf(d)
	switch d.Kind {
	case orchestrators.KindDatabase:
		return o.orGeneric(o.dbCall("start", ref.server), func() error { return o.onPremiseOrchestrator.Start(d, node) })
	case orchestrators.KindProxy:
		return o.orGeneric(o.proxyCall("start", ref.proxy), func() error { return o.onPremiseOrchestrator.Start(d, node) })
	case orchestrators.KindHost:
		_, err := o.hostActionOn(scriptActionHostStart, ref.host(), false)
		return err
	}
	return o.onPremiseOrchestrator.Start(d, node)
}

func (o *scriptOrchestrator) Stop(d ServiceDescription, node string) error {
	ref := o.cluster.serviceOf(d)
	switch d.Kind {
	case orchestrators.KindDatabase:
		return o.orGeneric(o.dbCall("stop", ref.server), func() error { return o.onPremiseOrchestrator.Stop(d, node) })
	case orchestrators.KindProxy:
		return o.orGeneric(o.proxyCall("stop", ref.proxy), func() error { return o.onPremiseOrchestrator.Stop(d, node) })
	case orchestrators.KindHost:
		_, err := o.hostActionOn(scriptActionHostStop, ref.host(), false)
		return err
	}
	return o.onPremiseOrchestrator.Stop(d, node)
}

// Restart: a database's restart (no generic path: exit 3 is not supported, the caller runs stop,
// wait, start); the reboot of a host.
func (o *scriptOrchestrator) Restart(d ServiceDescription, node string, rid string) error {
	ref := o.cluster.serviceOf(d)
	switch d.Kind {
	case orchestrators.KindDatabase:
		_, err := o.run(o.dbCall("restart", ref.server, "REPLICATION_MANAGER_NODE="+node, "REPLICATION_MANAGER_RID="+rid))
		return err
	case orchestrators.KindHost:
		_, err := o.hostActionOn(scriptActionHostReboot, ref.host(), false)
		return err
	}
	return o.onPremiseOrchestrator.Restart(d, node, rid)
}

func (o *scriptOrchestrator) Freeze(d ServiceDescription) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.onPremiseOrchestrator.Freeze(d)
	}
	_, err := o.run(o.dbCall("freeze", o.cluster.serviceOf(d).server))
	return err
}

func (o *scriptOrchestrator) Unfreeze(d ServiceDescription) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.onPremiseOrchestrator.Unfreeze(d)
	}
	_, err := o.run(o.dbCall("unfreeze", o.cluster.serviceOf(d).server))
	return err
}

// Refresh: a database's update-service-config (the image and its pull policy) and its
// refresh-service-definition (live, the kept image in REPLICATION_MANAGER_KEEP_IMAGE).
func (o *scriptOrchestrator) Refresh(d ServiceDescription, how Refresh) error {
	if d.Kind == orchestrators.KindDatabase && !how.Inert {
		server := o.cluster.serviceOf(d).server
		switch how.Scope {
		case orchestrators.RefreshImage:
			_, err := o.run(o.dbCall("update-service-config", server, "REPLICATION_MANAGER_FORCE_PULL="+strconv.FormatBool(how.ForcePull)))
			return err
		case orchestrators.RefreshDefinition:
			_, err := o.run(o.dbCall("refresh-service-definition", server, "REPLICATION_MANAGER_KEEP_IMAGE="+strconv.FormatBool(how.KeepImage)))
			return err
		}
	}
	return o.onPremiseOrchestrator.Refresh(d, how)
}

func (o *scriptOrchestrator) Upgrade(d ServiceDescription) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.onPremiseOrchestrator.Upgrade(d)
	}
	c := o.dbCall("upgrade", o.cluster.serviceOf(d).server)
	c.long = true
	return o.orGeneric(c, func() error { return o.onPremiseOrchestrator.Upgrade(d) })
}

func (o *scriptOrchestrator) RunningImage(d ServiceDescription) (string, error) {
	if d.Kind != orchestrators.KindDatabase {
		return o.onPremiseOrchestrator.RunningImage(d)
	}
	out, err := o.run(o.dbCall("service-image", o.cluster.serviceOf(d).server))
	return lastAnswerLine(out), err
}

func (o *scriptOrchestrator) WorkingNode(d ServiceDescription) (string, error) {
	if d.Kind != orchestrators.KindDatabase {
		return o.onPremiseOrchestrator.WorkingNode(d)
	}
	out, err := o.run(o.dbCall("working-node", o.cluster.serviceOf(d).server))
	return lastAnswerLine(out), err
}

// lastAnswerLine is the last non-empty line of an answer.
func lastAnswerLine(out []byte) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// hostAction runs a host action of the contract on a database server and reads its answer.
func (o *scriptOrchestrator) hostAction(action string, server *ServerMonitor, long bool, env ...string) (HostAnswer, error) {
	return o.hostActionOn(action, DatabaseHost(server), long, env...)
}

// hostActionOn runs a host action of the contract on a database server (kind database) or a
// proxy (kind proxy) and reads its answer.
func (o *scriptOrchestrator) hostActionOn(action string, t HostTarget, long bool, env ...string) (HostAnswer, error) {
	var c scriptCall
	if t.Kind() == hostKindProxy {
		c = o.proxyCall(action, t.Proxy)
		c.env = env
	} else {
		c = o.dbCall(action, t.Server, env...)
	}
	c.long = long
	if vm, ok, err := o.cluster.hostVMOf(t); err == nil && ok {
		c.env = append(c.env, "REPLICATION_MANAGER_HOST_NODE="+vm.Node, "REPLICATION_MANAGER_HOST_VMID="+vm.VMID)
	}
	out, err := o.run(c)
	ans, perr := parseHostAnswer(out)
	if err != nil {
		return ans, err
	}
	if perr != nil {
		return ans, fmt.Errorf("orchestrator %s: %s of %s: %w", o.name, action, t.URL(), perr)
	}
	return ans, nil
}

// parseHostAnswer reads the JSON object of a host action; nothing on stdout is an empty answer.
func parseHostAnswer(out []byte) (HostAnswer, error) {
	var ans HostAnswer
	out = bytes.TrimSpace(out)
	if len(out) == 0 {
		return ans, nil
	}
	// the answer is the last line: a progress output may come before it
	if i := bytes.LastIndexByte(out, '\n'); i >= 0 {
		out = out[i+1:]
	}
	if err := json.Unmarshal(out, &ans); err != nil {
		return ans, fmt.Errorf("the answer is not a JSON object: %w", err)
	}
	return ans, nil
}

// HostStatus is the status action of the host under a database server.
func (o *scriptOrchestrator) HostStatus(d ServiceDescription) (HostStatus, error) {
	if d.Kind != orchestrators.KindHost {
		return o.onPremiseOrchestrator.HostStatus(d)
	}
	ans, err := o.hostActionOn(scriptActionHostStatus, o.cluster.serviceOf(d).host(), false)
	if err != nil {
		return HostStatus{State: "unknown"}, err
	}
	state := ans.State
	if state == "" {
		state = "unknown"
	}
	return HostStatus{Node: ans.Node, VMID: ans.VMID, State: state, Uptime: time.Duration(ans.Uptime) * time.Second}, nil
}

// provisionHost asks the executable for the VM of a database server or a proxy (provision-host,
// kind database or proxy) and waits for it to be ready for the on-premise provisioning
// (provisionHostThroughContract, prov_host_guest.go); an exit 3 is nothing to create. The
// unprovision (unprovision-host) destroys only a VM the executable created (its tag); an exit 3
// is nothing to destroy.
func (o *scriptOrchestrator) provisionHost(t HostTarget) error {
	if o.cluster.hostTemplate(t) != "" {
		if _, err := o.executableFor(scriptActionProvisionHost, t.URL(), true); err != nil {
			return fmt.Errorf("no VM created for %s from %s: %w", t.URL(), hostTemplateSetting(t), err)
		}
	} else if t.Kind() == hostKindProxy {
		return nil
	}
	return o.cluster.provisionHostThroughContract(o, t)
}

// hostServicePorts are the TCP ports the service of a host listens on, for a backend that opens
// them in the VM's firewall (a security group): a database server's port; a proxy's port (its
// admin or API port, the one replication-manager drives it on) and its write, read and read-write
// ports, each once, in that order.
func hostServicePorts(t HostTarget) []string {
	if t.Proxy == nil {
		return []string{t.Port()}
	}
	ports := []string{t.Proxy.GetPort()}
	for _, p := range []int{t.Proxy.GetWritePort(), t.Proxy.GetReadPort(), t.Proxy.GetReadWritePort()} {
		if p > 0 && !slices.Contains(ports, strconv.Itoa(p)) {
			ports = append(ports, strconv.Itoa(p))
		}
	}
	return ports
}

// scriptHostEnv is the guest the executable creates for a database server or a proxy: its name,
// size, access, the tag that marks it repman's, its DNS domain, the template to clone and the
// image a missing template is built from (its SHA-512 with it), its data volume (type,
// filesystem, mount point: a cloud whose guest formats it at the first boot; the proxy's data
// directory for a proxy), and the TCP ports its service listens on (hostServicePorts).
func (cluster *Cluster) scriptHostEnv(t HostTarget, spec hostGuestSpec) []string {
	var datadir string
	if t.Kind() == hostKindProxy {
		datadir = cluster.proxyLayout(t.Proxy).Datadir
	} else {
		datadir = cluster.databaseLayout(t.Server).Datadir
		if datadir == "" {
			datadir = "/var/lib/mysql"
		}
	}
	return []string{
		"REPLICATION_MANAGER_HOST_NAME=" + spec.Name,
		"REPLICATION_MANAGER_HOST_CORES=" + strconv.Itoa(spec.Cores),
		"REPLICATION_MANAGER_HOST_MEMORY_MB=" + strconv.Itoa(spec.MemoryMB),
		"REPLICATION_MANAGER_HOST_DISK_GB=" + strconv.Itoa(spec.DiskGB),
		"REPLICATION_MANAGER_HOST_DATA_VOLUME_TYPE=" + cluster.Conf.ProvVolumeData,
		"REPLICATION_MANAGER_HOST_USER=" + spec.User,
		"REPLICATION_MANAGER_HOST_PUBLIC_KEY=" + spec.PublicKey,
		"REPLICATION_MANAGER_HOST_TAG=" + cluster.hostVMTag(),
		"REPLICATION_MANAGER_HOST_DOMAIN=" + cluster.hostNetworkDomainOf(t),
		"REPLICATION_MANAGER_HOST_TEMPLATE=" + cluster.hostTemplate(t),
		"REPLICATION_MANAGER_HOST_IMAGE_URL=" + strings.TrimSpace(cluster.Conf.ProvDbHostImageURL),
		"REPLICATION_MANAGER_HOST_IMAGE_CHECKSUM=" + strings.ToLower(strings.TrimSpace(cluster.Conf.ProvDbHostImageChecksum)),
		"REPLICATION_MANAGER_HOST_NETWORK=" + cluster.Conf.ProvNetCNICluster,
		"REPLICATION_MANAGER_HOST_ADDRESS=" + misc.Unbracket(t.Host()),
		"REPLICATION_MANAGER_HOST_DATA_FS=" + cluster.Conf.ProvDiskFS,
		"REPLICATION_MANAGER_HOST_DATA_DIR=" + datadir,
		"REPLICATION_MANAGER_HOST_SSH_PORT=" + strconv.Itoa(cluster.Conf.OnPremiseSSHPort),
		"REPLICATION_MANAGER_HOST_PORTS=" + strings.Join(hostServicePorts(t), ","),
	}
}

// scriptRun is what runBoundedScript observed of one run.
type scriptRun struct {
	stdout   []byte
	err      error  // nil: exit 0
	exit     string // "exit N", "not started", "killed after <timeout>"
	exitCode int    // -1 when the program did not exit by itself
	timedOut bool
	lastErr  string // the last non-empty line of stderr, its secrets masked
}

// runBoundedScript runs one program of the client's on the replication-manager host, the one way
// the orchestrator script contract and the pre and post scripts of the actions run theirs: in its
// own process group, killed with its children at timeout (F2: a hung script never holds the
// action), its stdout and stderr kept up to scriptStdoutMax (F4), each line of them, every secret
// of env masked (F10), handed to onStderr and onStdout. stdin may be nil.
func runBoundedScript(timeout time.Duration, exe string, args []string, env []string, stdin []byte, onStderr, onStdout func(string)) scriptRun {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, args...)
	snapshotCmdOwnGroup(cmd) // the executable and its children (an ansible run) end at the deadline
	cmd.WaitDelay = 10 * time.Second
	cmd.Env = env
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	stdout, stderr := &scriptOutput{max: scriptStdoutMax}, &scriptOutput{max: scriptStdoutMax}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	res := scriptRun{err: cmd.Run(), exitCode: -1}
	// the executable's output may echo a secret of its environment: masked in every line kept
	redact := scriptRedactor(env)
	misc.ReadLines(bytes.NewReader(stderr.Bytes()), 0, func(line string, _ bool) {
		if line = strings.TrimSpace(redact(line)); line != "" {
			res.lastErr = line
			if onStderr != nil {
				onStderr(line)
			}
		}
	})
	misc.ReadLines(bytes.NewReader(stdout.Bytes()), 0, func(line string, _ bool) {
		if line = strings.TrimSpace(redact(line)); line != "" && onStdout != nil {
			onStdout(line)
		}
	})
	res.stdout = stdout.Bytes()
	if res.err == nil {
		res.exit, res.exitCode = "exit 0", 0
		return res
	}
	res.exit = "not started"
	if cmd.ProcessState != nil {
		res.exit = "exit " + strconv.Itoa(cmd.ProcessState.ExitCode())
	}
	if ctx.Err() == context.DeadlineExceeded {
		res.timedOut = true
		res.exit = "killed after " + timeout.String()
		return res
	}
	var exitErr *exec.ExitError
	if errors.As(res.err, &exitErr) {
		res.exitCode = exitErr.ExitCode()
	}
	return res
}

// scriptOutput keeps the first max bytes of an output and drops the rest (F4), never blocking
// the executable on a full pipe.
type scriptOutput struct {
	bytes.Buffer
	max int
}

func (w *scriptOutput) Write(p []byte) (int, error) {
	if room := w.max - w.Len(); room > 0 {
		if len(p) > room {
			w.Buffer.Write(p[:room])
		} else {
			w.Buffer.Write(p)
		}
	}
	return len(p), nil
}

// contractResizer resizes like the on-premise backend (the client change script, else a
// restart: scriptResizer) and grows the data volume live through the executable's
// resize-data-volume, then the filesystem in the guest over SSH. An exit 3, or a server without
// a recorded VM, keeps the on-premise path.
type contractResizer struct {
	scriptResizer
	o *scriptOrchestrator
}

func (r contractResizer) ResizeDisk(server *ServerMonitor, gb int) (bool, error) {
	cluster := r.cluster
	vm, ok, err := cluster.hostVM(server)
	if err != nil {
		return false, err
	}
	if !ok {
		return r.scriptResizer.ResizeDisk(server, gb)
	}
	ans, err := r.o.hostAction(scriptActionResizeDataVolume, server, true, "REPLICATION_MANAGER_DISK_SIZE_GB="+strconv.Itoa(gb))
	if errors.Is(err, ErrOrchestratorNotSupported) {
		return r.scriptResizer.ResizeDisk(server, gb)
	}
	if err != nil {
		// the volume and its data unchanged: applyDiskResize keeps it as WARN0226
		return false, err
	}
	switch {
	case ans.DataVolumeSizeGB > gb:
		// never a shrink: the declaration moved, the volume and its data did not (WARN0221)
		cluster.logHostVM(config.LvlWarn, "the data volume of %s (VM %s/%s) stays at %d GB: a volume never shrinks (prov-db-disk-size %d GB)", server.URL, vm.Node, vm.VMID, ans.DataVolumeSizeGB, gb)
		server.DiskQuotaAbove = &DiskQuotaAbove{DeclaredGB: gb, VolumeBytes: int64(ans.DataVolumeSizeGB) << 30, Since: time.Now()}
		return false, nil
	case ans.DataVolumeSizeGB < gb:
		return false, fmt.Errorf("orchestrator %s: resize-data-volume of %s answered %d GB, %d GB asked", r.o.name, server.URL, ans.DataVolumeSizeGB, gb)
	case ans.State == "unchanged":
		server.DiskQuotaAbove = nil
		return true, nil
	}
	if ans.DataVolumeSerial == "" {
		return false, fmt.Errorf("orchestrator %s: resize-data-volume of %s answered no dataVolumeSerial: the filesystem cannot be grown", r.o.name, server.URL)
	}
	if err := cluster.growGuestDataFilesystem(server, ans.DataVolumeSerial, gb); err != nil {
		return false, err
	}
	server.DiskQuotaAbove = nil
	return true, nil
}
