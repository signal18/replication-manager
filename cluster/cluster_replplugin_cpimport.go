// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster/replplugin/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// The cpimport loader of a ColumnStore index's versions (CDC_CORE.md, "The cpimport loader";
// replication-plugin-columnstore-cpimport). The plugin streams a version's rows from a receiver of
// its own and asks for the load in its status (wire.CpimportRequest); replication-manager arms the
// jobs task cpimport on the child's server (the remote backup's path: the cookie dbjobs finds
// through /needs/cpimport, /actions/receive-task/cpimport answering the receiver's port and the
// load's arguments), and when dbjobs reports the end (job-state done or error, its result in the
// body) writes the result frame on the plugin's stdin. The jobs check the database node first
// (/dev/shm, the ColumnStore ports, cpimport): a failed preflight is a fallback (the plugin loads
// with LOAD DATA) and WARN0383 on the server (configuration domain) until a load succeeds there.

// cpimportCookie: the wait cookie of the cpimport task (API jobs mode)
const cpimportCookie = "cookie_waitcpimport"

// cpimportArm is a load armed for dbjobs: the plugin's request, the runner it answers, the
// server it runs on, the receiver port taken out of the sender ports while it is armed.
type cpimportArm struct {
	req     wire.CpimportRequest
	path    string // the plugin's TOML (its runner)
	server  *ServerMonitor
	port    string
	pooled  bool // port was taken out of SstAvailablePorts
	taken   bool // dbjobs asked for its receiver
	at      time.Time
	settled bool // its result sent
}

// cpimportReport is the "result" member dbjobs sends with the cpimport task's state.
type cpimportReport struct {
	Rows      int64  `json:"rows"`
	Errors    int64  `json:"errors"`
	Exit      int    `json:"exit"`
	Message   string `json:"message"`
	Preflight bool   `json:"preflight"` // the database node's check failed: nothing was read
}

// sendInput writes a frame on the running process's stdin; an error when none runs.
func (r *replPluginRunner) sendInput(in wire.Input, payload []byte) error {
	r.inMu.Lock()
	defer r.inMu.Unlock()
	if r.stdin == nil {
		return fmt.Errorf("replication plugin %s is not running", r.cfg.Plugin)
	}
	return wire.WriteInput(r.stdin, in, payload)
}

// checkCpimportRequests arms the new requests of a plugin's status, disarms those the plugin
// dropped (it fell back, or the version was dropped), and raises WARN0383 for the servers whose
// last preflight failed. Every tick, from checkReplPluginStates.
func (cluster *Cluster) checkCpimportRequests(r *replPluginRunner, st *wire.Status) {
	cluster.cpimportMu.Lock()
	defer cluster.cpimportMu.Unlock()
	if cluster.cpimportArms == nil {
		cluster.cpimportArms = map[string]*cpimportArm{}
	}
	open := map[string]bool{}
	for _, req := range st.CpimportRequests {
		open[req.ID] = true
		if cluster.cpimportArms[req.ID] != nil {
			continue
		}
		cluster.armCpimportLocked(r, req)
	}
	for id, a := range cluster.cpimportArms {
		if a.path == r.path && !open[id] {
			cluster.disarmCpimportLocked(a)
			delete(cluster.cpimportArms, id)
		}
	}
}

// raiseCpimportPreflight raises WARN0383 for each server whose last cpimport preflight failed
// (the configuration domain, server level: the node lacks what cpimport needs), every tick.
func (cluster *Cluster) raiseCpimportPreflight() {
	cluster.cpimportMu.Lock()
	defer cluster.cpimportMu.Unlock()
	if !cluster.Conf.ReplicationPluginColumnstoreCpimport {
		cluster.cpimportPreflight = nil
		return
	}
	urls := make([]string, 0, len(cluster.cpimportPreflight))
	for u := range cluster.cpimportPreflight {
		urls = append(urls, u)
	}
	sort.Strings(urls)
	for _, u := range urls {
		cluster.ConfigStateMachine.AddState("WARN0383@"+u, state.State{ErrType: config.LvlWarn, ErrKey: "WARN0383",
			ErrDesc: fmt.Sprintf(clusterError["WARN0383"], u, cluster.cpimportPreflight[u]), ErrFrom: "CONF", ServerUrl: u})
	}
}

// armCpimportLocked arms the load of req on the plugin's target server, or answers a fallback when
// it cannot run there. A server whose jobs are busy with another load is tried again at the next
// tick (the plugin falls back on its own after its pickup wait): one armed load per server, so
// never two loaders on one table.
func (cluster *Cluster) armCpimportLocked(r *replPluginRunner, req wire.CpimportRequest) {
	fallback := func(why string) {
		cluster.cpimportArms[req.ID] = &cpimportArm{req: req, path: r.path, at: time.Now(), settled: true}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "cpimport of %s.%s (plugin %s of %s): %s; the plugin loads it with LOAD DATA", req.Schema, req.Table, r.cfg.Plugin, cluster.Name, why)
		cluster.sendCpimportResult(r.path, wire.CpimportResult{ID: req.ID, Exit: -1, Fallback: true, Message: why})
	}
	server := cluster.GetServerFromURL(net.JoinHostPort(r.cfg.Target.Host, fmt.Sprint(r.cfg.Target.Port)))
	switch {
	case !cluster.Conf.ReplicationPluginColumnstoreCpimport:
		fallback("replication-plugin-columnstore-cpimport is off")
		return
	case server == nil || server.IsDown():
		fallback(fmt.Sprintf("its target %s:%d is not a running server of %s", r.cfg.Target.Host, r.cfg.Target.Port, cluster.Name))
		return
	case cluster.Conf.SchedulerJobsMode != "api":
		fallback("the cpimport task needs scheduler-jobs-mode api")
		return
	}
	for _, a := range cluster.cpimportArms {
		if !a.settled && strings.EqualFold(a.req.Schema+"."+a.req.Table, req.Schema+"."+req.Table) {
			return // never two loaders on one table: the other one first
		}
	}
	_, port, err := net.SplitHostPort(req.Addr)
	if err != nil || port == "" || port == "0" {
		fallback(fmt.Sprintf("the request's receiver %q has no port", req.Addr))
		return
	}
	if _, err := server.JobInsertTask(string(config.ConstTaskCpimport), port, cluster.Conf.MonitorAddress); err != nil {
		if !strings.Contains(err.Error(), "already in progress") {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "cpimport of %s.%s on %s not armed: %s", req.Schema, req.Table, server.URL, err)
		}
		return // tried again at the next tick
	}
	a := &cpimportArm{req: req, path: r.path, server: server, port: port, at: time.Now()}
	// the plugin's port is not handed to another receiver while the load waits for it
	if _, ok := cluster.SstAvailablePorts[port]; ok {
		delete(cluster.SstAvailablePorts, port)
		a.pooled = true
	}
	cluster.cpimportArms[req.ID] = a
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "cpimport of %s.%s armed on %s (plugin %s, receiver port %s)", req.Schema, req.Table, server.URL, r.cfg.Plugin, port)
}

// disarmCpimportLocked ends an arm the plugin no longer requests: its cookie withdrawn if dbjobs
// has not taken it, the task's slot freed if no end was reported, its port given back.
func (cluster *Cluster) disarmCpimportLocked(a *cpimportArm) {
	if a.server != nil && !a.settled {
		if !a.taken {
			a.server.delTaskCookie(string(config.ConstTaskCpimport))
		}
		// the task's slot freed: a load dbjobs never reported holds no later one
		a.server.JobsUpdateState(string(config.ConstTaskCpimport), "withdrawn: the plugin no longer waits for it", JobStateErrorExec, 1)
	}
	if a.pooled {
		cluster.SSTSenderFreePort(a.port)
		a.pooled = false
	}
}

// CpimportReceiver is the answer of receive-task/cpimport for server: the receiver's port and the
// load's arguments (base64 of one per line: the token, the database, the table, then cpimport's
// options), or an error when no load waits there.
func (cluster *Cluster) CpimportReceiver(server *ServerMonitor) (string, error) {
	cluster.cpimportMu.Lock()
	defer cluster.cpimportMu.Unlock()
	for _, a := range cluster.cpimportArms {
		if a.server == server && !a.settled && !a.taken {
			a.taken = true
			args := append([]string{a.req.Token, a.req.Schema, a.req.Table}, wire.CpimportArgs()...)
			return "RECEIVER_PORT=" + a.port + " CPIMPORT_ARGS=" + base64.StdEncoding.EncodeToString([]byte(strings.Join(args, "\n"))), nil
		}
	}
	return "", fmt.Errorf("no cpimport load waiting on %s", server.URL)
}

// CpimportReported takes dbjobs' end of the cpimport task on server (job-state done or error, the
// body's "result"): the result frame written on the plugin's stdin; a failed preflight is a
// fallback and WARN0383 on the server until a load succeeds there.
func (cluster *Cluster) CpimportReported(server *ServerMonitor, done bool, raw json.RawMessage) {
	var rep cpimportReport
	parsed := len(raw) > 0 && json.Unmarshal(raw, &rep) == nil
	cluster.cpimportMu.Lock()
	var a *cpimportArm
	for _, x := range cluster.cpimportArms {
		if x.server == server && x.taken && !x.settled {
			a = x
			break
		}
	}
	if a == nil {
		cluster.cpimportMu.Unlock()
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "cpimport end reported by %s with no load armed there: ignored", server.URL)
		return
	}
	a.settled = true
	if a.pooled {
		cluster.SSTSenderFreePort(a.port)
		a.pooled = false
	}
	res := wire.CpimportResult{ID: a.req.ID, Rows: rep.Rows, Errors: rep.Errors, Exit: rep.Exit, Message: rep.Message}
	switch {
	case !parsed:
		res.Exit, res.Message = -1, "dbjobs reported no result (a replication-manager-cli without --result?)"
		if !done {
			res.Message = "dbjobs reported an error and no result"
		}
	case rep.Preflight:
		res.Fallback = true
		if cluster.cpimportPreflight == nil {
			cluster.cpimportPreflight = map[string]string{}
		}
		cluster.cpimportPreflight[server.URL] = rep.Message
	case !done && res.Exit == 0:
		res.Exit = -1
	}
	if res.OK() && done {
		delete(cluster.cpimportPreflight, server.URL)
	}
	path := a.path
	cluster.cpimportMu.Unlock()
	lvl := config.LvlInfo
	if !res.OK() {
		lvl = config.LvlWarn
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, lvl, "cpimport of %s.%s on %s ended: %d rows, %d refused, exit %d, fallback %t: %s", a.req.Schema, a.req.Table, server.URL, res.Rows, res.Errors, res.Exit, res.Fallback, res.Message)
	cluster.sendCpimportResult(path, res)
}

// sendCpimportResult writes the result frame on the stdin of the plugin of path.
func (cluster *Cluster) sendCpimportResult(path string, res wire.CpimportResult) {
	b, err := json.Marshal(res)
	if err != nil {
		return
	}
	cluster.replPluginsMu.Lock()
	r := cluster.replPlugins[path]
	cluster.replPluginsMu.Unlock()
	if r == nil {
		return // stopped: its load is gone with its process
	}
	if err := r.sendInput(wire.Input{Type: wire.InputCpimportResult}, b); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "cpimport result %s not sent: %s", res.ID, err)
	}
}
