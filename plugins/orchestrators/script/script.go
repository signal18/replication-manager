// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package script is the backend of the orchestrator script contract
// (doc/implementation/cluster/ORCHESTRATOR_INTERFACE.md section 4): every operation runs one
// executable,
//
//	<executable> <action> <kind> <host> <port> <cluster>
//
// with the REPLICATION_MANAGER_* environment (the secrets there only, never on the command
// line: F10), the service's JSON on stdin, and the exit code deciding: 0 done, 3 not supported
// (replication-manager takes its generic path: the on-premise one over SSH, the embedded
// onpremise.Orchestrator), anything else, or a kill at the timeout, a failure.
//
// The executable is the client's own for type script (prov-orchestrator-script, F6), or one
// delivered for a type whose implementation is commercial: its absence answers as an exit 3 for
// every action, so the cluster keeps the on-premise path and has no host facet. It imports no
// cluster package: the cluster's seam (cluster/orchestrator_seam_script.go) gives it its settings,
// the delivered executable's lookup, the states of the failures and the handles of the services
// (doc/implementation/cluster/SERVICE_DESCRIPTION.md section 8).
package script

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"github.com/signal18/replication-manager/plugins/orchestrators/onpremise"
	"github.com/signal18/replication-manager/plugins/signature"
	"github.com/signal18/replication-manager/utils/misc"
)

// Orchestrator is the script contract as the cluster's orchestrator: it implements
// orchestrators.Service itself, the on-premise Service embedded as the generic path of an exit 3.
type Orchestrator struct {
	*onpremise.Orchestrator
	seam Seam
}

var (
	_ orchestrators.Service       = (*Orchestrator)(nil)
	_ orchestrators.Upgrader      = (*Orchestrator)(nil)
	_ orchestrators.InstanceReads = (*Orchestrator)(nil)
	_ orchestrators.Fallback      = (*Orchestrator)(nil)
)

// The host actions of the contract, answered on stdout by a JSON object (HostAnswer).
const (
	ActionProvisionHost    = "provision-host"
	ActionUnprovisionHost  = "unprovision-host"
	ActionHostStatus       = "host-status"
	ActionHostStart        = "host-start"
	ActionHostStop         = "host-stop"
	ActionHostReboot       = "host-reboot"
	ActionResizeDataVolume = "resize-data-volume"
)

// hostActions are the contract's host actions, the only ones a delivered executable implements: it
// answers 3 to every other, left to replication-manager.
var hostActions = []string{ActionProvisionHost, ActionUnprovisionHost, ActionHostStatus,
	ActionHostStart, ActionHostStop, ActionHostReboot, ActionResizeDataVolume}

// exitNotSupported is the exit code of an action the executable leaves to repman.
const exitNotSupported = 3

// exitRefused is the exit code of an action the infrastructure refuses for good (a credential,
// a privilege, no such machine): a failure as any other, that a wait does not retry
// (ErrOrchestratorRefused).
const exitRefused = 4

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

// ErrExecutableMissing: no executable to run (prov-orchestrator-script empty, the delivered
// orchestrator-<type> not installed). Any other error of the lookup is an executable installed
// and refused (its signature, its wire, its licence), which opens ERR00149 (Run).
var ErrExecutableMissing = errors.New("no orchestrator executable")

// ExecutableMissing is the error of a missing executable: its message, and
// errors.Is(err, ErrExecutableMissing).
type ExecutableMissing struct{ Msg string }

func (e ExecutableMissing) Error() string        { return e.Msg }
func (e ExecutableMissing) Is(target error) bool { return target == ErrExecutableMissing }

// Settings are the keys the contract reads, copied at each call.
type Settings struct {
	// ClusterName is the cluster's name, the last argument of every call.
	ClusterName string
	// Script is prov-orchestrator-script, the executable of type script.
	Script string
	// ScriptEnv is prov-orchestrator-script-env, its key=value pairs.
	ScriptEnv string
}

// Seam is what the cluster gives the backend at its construction.
type Seam struct {
	// Name is the orchestrator's configured name; Type its type (script, or a delivered one).
	Name string
	Type string
	// Settings are the keys the contract reads, copied at each call.
	Settings func() Settings
	// Timeout is prov-orchestrator-script-timeout for a long action, a third of it otherwise.
	Timeout func(long bool) time.Duration
	// Delivered is the delivered executable of a commercial type, or why there is none
	// (ExecutableMissing, or the refusal of an installed one).
	Delivered func(typ string) (string, error)
	// ExecEnv is the environment of the cluster's scripts (the API URL and login, the cluster);
	// OwnKeysEnv the settings only the type carries, as REPLICATION_MANAGER_<KEY>.
	ExecEnv    func() []string
	OwnKeysEnv func() []string
	// Log is the orchestrator module's logger.
	Log func(level string, format string, args ...interface{})
	// The states of ERR00149: a failure of an action on a target until the same action succeeds
	// there, a refusal of the executable until it is accepted or gone. FailureText is the state's
	// text (exit: how the run ended, last: the last line of its error).
	SetFailure    func(target, action, text string, service bool)
	ClearFailure  func(target, action string)
	SetRefusal    func(target, action, text string, service bool)
	ClearRefusals func()
	FailureText   func(action, target, exit, last string) string
	// Database, Proxy and Host resolve a description to the service's handle.
	Database func(d orchestrators.ServiceDescription) Target
	Proxy    func(d orchestrators.ServiceDescription) Target
	Host     func(d orchestrators.ServiceDescription) HostHandle
}

// Target is the service an action acts on: a database server or a proxy.
type Target interface {
	// Kind is the contract's kind: database or proxy.
	Kind() string
	// Host and Port are the service's address (a host in brackets, an IPv6 address, is unbracketed).
	Host() string
	Port() string
	// URL names the service in the states and the errors.
	URL() string
	// Env is the service's REPLICATION_MANAGER_* variables: its name, id and login.
	Env() []string
	// Stdin is the service's JSON as the API serves it (the password fields absent, F10).
	Stdin() []byte
}

// HostHandle is the host (VM) under a database server or a proxy: the guest's target, its VM and
// the creation's steps the cluster keeps (the checks before, the record of the VM, the waits of
// its first boot).
type HostHandle interface {
	Target
	// VM is the guest's VM recorded in prov-db-host-vmids.
	VM() (node string, vmid string, ok bool)
	// Template is the template the guest's VM is cloned from, "" for none; TemplateSetting names
	// the setting it comes from.
	Template() string
	TemplateSetting() string
	// ProvisionHost creates the VM through the contract's provision-host and waits for it;
	// UnprovisionHost destroys it through unprovision-host.
	ProvisionHost() error
	UnprovisionHost() error
}

// Call is one run of the executable.
type Call struct {
	Action string
	Kind   string // database, proxy, cluster
	Host   string
	Port   string
	Target Target   // the service of the action, nil for the cluster kind
	Env    []string // the action's own REPLICATION_MANAGER_* additions
	Long   bool     // provision, unprovision, the host creation and the host power actions (a guest's shutdown) get the whole timeout
}

// New is the backend of one orchestrator over base, the on-premise Service of its generic path.
func New(base *onpremise.Orchestrator, seam Seam) *Orchestrator {
	return &Orchestrator{Orchestrator: base, seam: seam}
}

// Type is the configured type.
func (o *Orchestrator) Type() string { return o.seam.Type }

// Traits are the on-premise ones (the generic path) plus the host facet: the executable may
// drive the machines (the seven host actions); an exit 3 there leaves the host alone.
func (o *Orchestrator) Traits() orchestrators.OrchestratorTraits {
	t := o.Orchestrator.Traits()
	t.HasHost = true
	t.Delivery = orchestrators.DeliveryPackages
	return t
}

// notSupported is an exit 3: ErrOrchestratorNotSupported for the callers.
func (o *Orchestrator) notSupported(action string) error {
	return fmt.Errorf("%w: %s on %s (%s)", orchestrators.ErrOrchestratorNotSupported, action, o.Name(), o.Type())
}

// ExecutableFor is the executable for one action on a target. An executable installed and
// refused (its signature, its wire, its licence) is asked nothing. For a host action, the only
// ones a delivered executable implements, ERR00149 names the refusal on that target; any other
// action takes replication-manager's own path, as the delivered executables' exit 3 to it gives:
// nothing failed, no state. A refusal is the executable's, not the action's: the next call that
// finds the executable accepted (a build this replication-manager runs delivered) or gone closes
// every refusal of this orchestrator, whatever its action and target. A missing executable opens
// nothing (the feature unused: the callers say what it stops).
func (o *Orchestrator) ExecutableFor(action, target string, service bool) (string, error) {
	exe, err := o.executable()
	if err == nil || errors.Is(err, ErrExecutableMissing) {
		o.seam.ClearRefusals()
	} else if slices.Contains(hostActions, action) {
		o.seam.SetRefusal(target, action, o.seam.FailureText(action, target, "refused", err.Error()), service)
	}
	return exe, err
}

// executable is the program the contract runs: prov-orchestrator-script for type script, the
// delivered orchestrator-<type> otherwise; an error saying why there is none (every action then
// answers not supported).
func (o *Orchestrator) executable() (string, error) {
	if o.seam.Type == config.ConstOrchestratorScript {
		if p := strings.TrimSpace(o.seam.Settings().Script); p != "" {
			return p, nil
		}
		return "", ExecutableMissing{"prov-orchestrator-script is empty"}
	}
	return o.seam.Delivered(o.seam.Type)
}

// env is the environment of a run: the cluster's (the API URL and login, the cluster), the
// contract's variables (its wire version among them, which an executable of another wire
// refuses, as the replication plugins refuse theirs), the service's, the action's, the keys the
// orchestrator's type owns (its API endpoint and credentials, decrypted: in the environment only,
// F10), then the prov-orchestrator-script-env pairs.
func (o *Orchestrator) env(c Call, s Settings) []string {
	env := o.seam.ExecEnv()
	env = append(env,
		"REPLICATION_MANAGER_ORCHESTRATOR="+o.Name(),
		"REPLICATION_MANAGER_ORCHESTRATOR_TYPE="+o.seam.Type,
		"REPLICATION_MANAGER_ORCHESTRATOR_WIRE_VERSION="+strconv.Itoa(pluginsig.OrchestratorWireVersion),
		"REPLICATION_MANAGER_ACTION="+c.Action,
		"REPLICATION_MANAGER_KIND="+c.Kind,
		"REPLICATION_MANAGER_SERVER_HOST="+c.Host,
		"REPLICATION_MANAGER_SERVER_PORT="+c.Port,
	)
	if c.Target != nil {
		env = append(env, c.Target.Env()...)
	}
	env = append(env, c.Env...)
	env = append(env, o.seam.OwnKeysEnv()...)
	for _, pair := range strings.Split(s.ScriptEnv, ",") {
		if pair = strings.TrimSpace(pair); strings.Contains(pair, "=") {
			env = append(env, pair)
		}
	}
	return env
}

// stdin is the service's JSON; for the cluster kind its name and orchestrator.
func (o *Orchestrator) stdin(c Call, s Settings) []byte {
	if c.Target != nil {
		return c.Target.Stdin()
	}
	b, err := json.Marshal(map[string]string{"name": s.ClusterName, "orchestrator": o.Name(), "orchestratorType": o.seam.Type})
	if err != nil {
		return []byte("{}")
	}
	return b
}

// target is what an action acts on, as the state names it: the server, the proxy, the cluster.
func (c Call) target(clusterName string) string {
	if c.Target != nil {
		return c.Target.URL()
	}
	return clusterName
}

// Run runs one action: the command line logged first (F11: it carries no secret), stdout kept
// (bounded) and logged at DEBUG, stderr logged at WARNING, both attributed to the server when
// there is one. An exit 3 is ErrOrchestratorNotSupported; another failure carries the action,
// the host and the last stderr line.
func (o *Orchestrator) Run(c Call) ([]byte, error) {
	s := o.seam.Settings()
	exe, xerr := o.ExecutableFor(c.Action, c.target(s.ClusterName), c.Target != nil)
	if xerr != nil {
		return nil, fmt.Errorf("%w: %s", o.notSupported(c.Action), xerr)
	}
	args := []string{c.Action, c.Kind, c.Host, c.Port, s.ClusterName}
	o.seam.Log(config.LvlInfo, "Orchestrator %s: %s %s", o.Name(), exe, strings.Join(orchestrators.QuoteArgs(args), " "))
	res := orchestrators.RunBoundedScript(o.seam.Timeout(c.Long), exe, args, o.env(c, s), o.stdin(c, s),
		func(line string) { o.log(c, config.LvlWarn, line) }, func(line string) { o.log(c, config.LvlDbg, line) })
	target := c.target(s.ClusterName)
	err := res.Err
	if err == nil {
		o.seam.ClearFailure(target, c.Action)
		return res.Stdout, nil
	}
	exit := res.Exit
	if res.TimedOut {
		exit += ", prov-orchestrator-script-timeout"
	}
	if !res.TimedOut && res.ExitCode == exitNotSupported {
		return res.Stdout, o.notSupported(c.Action)
	}
	lastErr := res.LastErr
	if lastErr == "" {
		lastErr = err.Error()
	}
	o.seam.SetFailure(target, c.Action, o.seam.FailureText(c.Action, target, exit, lastErr), c.Target != nil)
	err = fmt.Errorf("orchestrator %s: %s of %s failed (%s): %s", o.Name(), c.Action, target, exit, lastErr)
	if !res.TimedOut && res.ExitCode == exitRefused {
		err = fmt.Errorf("%w (%w)", err, orchestrators.ErrOrchestratorRefused)
	}
	return res.Stdout, err
}

// log writes one output line of a run, the server's when there is one.
func (o *Orchestrator) log(c Call, level string, line string) {
	prefix := "Orchestrator " + o.Name() + " " + c.Action
	if c.Host != "" {
		prefix += " " + c.Host
	}
	o.seam.Log(level, "%s: %s", prefix, line)
}

// call is one action on a database server or a proxy.
func call(action string, t Target, env ...string) Call {
	return Call{Action: action, Kind: t.Kind(), Host: misc.Unbracket(t.Host()), Port: t.Port(), Target: t, Env: env}
}

// DatabaseCall is one action on the database server d describes.
func (o *Orchestrator) DatabaseCall(action string, d orchestrators.ServiceDescription, env ...string) Call {
	return call(action, o.seam.Database(d), env...)
}

// orGeneric runs the action and, on an exit 3, the generic path.
func (o *Orchestrator) orGeneric(c Call, generic func() error) error {
	_, err := o.Run(c)
	if errors.Is(err, orchestrators.ErrOrchestratorNotSupported) {
		return generic()
	}
	return err
}

// Check runs the check action; an exit 3 is the on-premise check (the hosts answer on SSH).
func (o *Orchestrator) Check() error {
	return o.orGeneric(Call{Action: "check", Kind: "cluster"}, o.Orchestrator.Check)
}

// Nodes are the nodes action's JSON array; an exit 3 is the on-premise list.
func (o *Orchestrator) Nodes() ([]orchestrators.Agent, error) {
	out, err := o.Run(Call{Action: "nodes", Kind: "cluster"})
	if errors.Is(err, orchestrators.ErrOrchestratorNotSupported) {
		return o.Orchestrator.Nodes()
	}
	if err != nil {
		return nil, err
	}
	var agents []orchestrators.Agent
	if err := json.Unmarshal(bytes.TrimSpace(out), &agents); err != nil {
		return nil, fmt.Errorf("orchestrator %s: nodes answered no JSON array of nodes: %w", o.Name(), err)
	}
	return agents, nil
}

// The Service of the script contract: the executable answers each action of a database, a
// proxy or the host (KindHost) under one; an exit 3 leaves it to the on-premise generic path
// (orGeneric) where the action has one.

// service is the target of a database server or a proxy, false for another kind.
func (o *Orchestrator) service(d orchestrators.ServiceDescription) (Target, bool) {
	switch d.Kind {
	case orchestrators.KindDatabase:
		return o.seam.Database(d), true
	case orchestrators.KindProxy:
		return o.seam.Proxy(d), true
	}
	return nil, false
}

func (o *Orchestrator) Provision(d orchestrators.ServiceDescription) error {
	if t, ok := o.service(d); ok {
		c := call("provision", t)
		c.Long = true
		return o.orGeneric(c, func() error { return o.Orchestrator.Provision(d) })
	}
	if d.Kind == orchestrators.KindHost {
		return o.provisionHost(o.seam.Host(d))
	}
	return o.Orchestrator.Provision(d)
}

func (o *Orchestrator) Unprovision(d orchestrators.ServiceDescription) error {
	if t, ok := o.service(d); ok {
		c := call("unprovision", t)
		c.Long = true
		return o.orGeneric(c, func() error { return o.Orchestrator.Unprovision(d) })
	}
	if d.Kind == orchestrators.KindHost {
		return o.seam.Host(d).UnprovisionHost()
	}
	return o.Orchestrator.Unprovision(d)
}

func (o *Orchestrator) Start(d orchestrators.ServiceDescription, node string) error {
	if t, ok := o.service(d); ok {
		return o.orGeneric(call("start", t), func() error { return o.Orchestrator.Start(d, node) })
	}
	if d.Kind == orchestrators.KindHost {
		_, err := o.hostAction(ActionHostStart, o.seam.Host(d), true)
		return err
	}
	return o.Orchestrator.Start(d, node)
}

func (o *Orchestrator) Stop(d orchestrators.ServiceDescription, node string) error {
	if t, ok := o.service(d); ok {
		return o.orGeneric(call("stop", t), func() error { return o.Orchestrator.Stop(d, node) })
	}
	if d.Kind == orchestrators.KindHost {
		_, err := o.hostAction(ActionHostStop, o.seam.Host(d), true)
		return err
	}
	return o.Orchestrator.Stop(d, node)
}

// Restart: a database's restart (no generic path: exit 3 is not supported, the caller runs stop,
// wait, start); the reboot of a host.
func (o *Orchestrator) Restart(d orchestrators.ServiceDescription, node string, rid string) error {
	switch d.Kind {
	case orchestrators.KindDatabase:
		_, err := o.Run(o.DatabaseCall("restart", d, "REPLICATION_MANAGER_NODE="+node, "REPLICATION_MANAGER_RID="+rid))
		return err
	case orchestrators.KindHost:
		_, err := o.hostAction(ActionHostReboot, o.seam.Host(d), true)
		return err
	}
	return o.Orchestrator.Restart(d, node, rid)
}

func (o *Orchestrator) Freeze(d orchestrators.ServiceDescription) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.Orchestrator.Freeze(d)
	}
	_, err := o.Run(o.DatabaseCall("freeze", d))
	return err
}

func (o *Orchestrator) Unfreeze(d orchestrators.ServiceDescription) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.Orchestrator.Unfreeze(d)
	}
	_, err := o.Run(o.DatabaseCall("unfreeze", d))
	return err
}

// Refresh: a database's update-service-config (the image and its pull policy) and its
// refresh-service-definition (live, the kept image in REPLICATION_MANAGER_KEEP_IMAGE).
func (o *Orchestrator) Refresh(d orchestrators.ServiceDescription, how orchestrators.Refresh) error {
	if d.Kind == orchestrators.KindDatabase && !how.Inert {
		switch how.Scope {
		case orchestrators.RefreshImage:
			_, err := o.Run(o.DatabaseCall("update-service-config", d, "REPLICATION_MANAGER_FORCE_PULL="+strconv.FormatBool(how.ForcePull)))
			return err
		case orchestrators.RefreshDefinition:
			_, err := o.Run(o.DatabaseCall("refresh-service-definition", d, "REPLICATION_MANAGER_KEEP_IMAGE="+strconv.FormatBool(how.KeepImage)))
			return err
		}
	}
	return o.Orchestrator.Refresh(d, how)
}

func (o *Orchestrator) Upgrade(d orchestrators.ServiceDescription) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.Orchestrator.Upgrade(d)
	}
	c := o.DatabaseCall("upgrade", d)
	c.Long = true
	return o.orGeneric(c, func() error { return o.Orchestrator.Upgrade(d) })
}

func (o *Orchestrator) RunningImage(d orchestrators.ServiceDescription) (string, error) {
	if d.Kind != orchestrators.KindDatabase {
		return o.Orchestrator.RunningImage(d)
	}
	out, err := o.Run(o.DatabaseCall("service-image", d))
	return lastAnswerLine(out), err
}

func (o *Orchestrator) WorkingNode(d orchestrators.ServiceDescription) (string, error) {
	if d.Kind != orchestrators.KindDatabase {
		return o.Orchestrator.WorkingNode(d)
	}
	out, err := o.Run(o.DatabaseCall("working-node", d))
	return lastAnswerLine(out), err
}

// lastAnswerLine is the last non-empty line of an answer.
func lastAnswerLine(out []byte) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// HostAction runs a host action of the contract on the host d describes (KindHost: a database
// server's, kind database, or a proxy's, kind proxy) and reads its answer.
func (o *Orchestrator) HostAction(action string, d orchestrators.ServiceDescription, long bool, env ...string) (HostAnswer, error) {
	return o.hostAction(action, o.seam.Host(d), long, env...)
}

func (o *Orchestrator) hostAction(action string, h HostHandle, long bool, env ...string) (HostAnswer, error) {
	c := call(action, h, env...)
	c.Long = long
	if node, vmid, ok := h.VM(); ok {
		c.Env = append(c.Env, "REPLICATION_MANAGER_HOST_NODE="+node, "REPLICATION_MANAGER_HOST_VMID="+vmid)
	}
	out, err := o.Run(c)
	ans, perr := parseHostAnswer(out)
	if err != nil {
		return ans, err
	}
	if perr != nil {
		return ans, fmt.Errorf("orchestrator %s: %s of %s: %w", o.Name(), action, h.URL(), perr)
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
func (o *Orchestrator) HostStatus(d orchestrators.ServiceDescription) (orchestrators.HostStatus, error) {
	if d.Kind != orchestrators.KindHost {
		return o.Orchestrator.HostStatus(d)
	}
	ans, err := o.hostAction(ActionHostStatus, o.seam.Host(d), false)
	if err != nil {
		return orchestrators.HostStatus{State: "unknown"}, err
	}
	state := ans.State
	if state == "" {
		state = "unknown"
	}
	return orchestrators.HostStatus{Node: ans.Node, VMID: ans.VMID, State: state, Uptime: time.Duration(ans.Uptime) * time.Second}, nil
}

// provisionHost asks the executable for the VM of a database server or a proxy (provision-host,
// kind database or proxy) and waits for it to be ready for the on-premise provisioning
// (ProvisionHost); an exit 3 is nothing to create. The unprovision (unprovision-host) destroys
// only a VM the executable created (its tag); an exit 3 is nothing to destroy. Without a
// template, a delivered executable creates nothing (the creation off, T14: they create from
// a template only) and is not asked, nor is any executable for a proxy; the client's own
// executable is asked for a database server.
func (o *Orchestrator) provisionHost(h HostHandle) error {
	if h.Template() != "" {
		if _, err := o.ExecutableFor(ActionProvisionHost, h.URL(), true); err != nil {
			return fmt.Errorf("no VM created for %s from %s: %w", h.URL(), h.TemplateSetting(), err)
		}
	} else if h.Kind() == "proxy" || o.seam.Type != config.ConstOrchestratorScript {
		return nil
	}
	return h.ProvisionHost()
}
