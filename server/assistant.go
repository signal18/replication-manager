// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

// Vigie, the assistant of the GUI (doc/implementation/cluster/ASSISTANT_PLUGIN.md): the instance's
// side. cluster/assistantplugin runs the plugin process under its bounds; this file gives it what
// it needs from the instance (the settings, where the plugins are delivered, the signature and
// licence checks, the data directory) and builds the context of a question: the live state of the
// cluster asked about, read under the asking user's rights, redacted. Its states are the
// instance's (GWARN034, GWARN035, GINF008), never a cluster's HA view; a refused plugin is WARN0206
// on every cluster, as for every family.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/cluster/assistantplugin"
	assistantwire "github.com/signal18/replication-manager/cluster/assistantplugin/wire"
	"github.com/signal18/replication-manager/cluster/logplugin"
	"github.com/signal18/replication-manager/config"
	repmanmcp "github.com/signal18/replication-manager/mcp"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/tidwall/gjson"
)

// The keys of the instance's Vigie states.
const (
	assistantCannotAnswerKey = "GWARN034@assistant"
	assistantRefusedKey      = "GWARN035@assistant"
	assistantFallbackKey     = "GINF008@assistant"
)

// The bounds of a question's live context (F4): the servers, their channels and the states listed,
// and the length of an error message (the plugin also cuts the text it writes from them).
const (
	assistantMaxServers  = 12
	assistantMaxChannels = 4
	assistantMaxStates   = 20
	assistantMaxError    = 512
)

// assistantState holds the runtime, created at its first use, and the forms the chat is filling
// for the users (assistant_forms.go).
type assistantState struct {
	once      sync.Once
	rt        *assistantplugin.Runtime
	formsOnce sync.Once
	forms     *assistantFormStore
	// the MCP tools Vigie launches when the MCP server does not run (assistant_run.go)
	toolsOnce sync.Once
	tools     *repmanmcp.MCPServer
}

// assistant is the instance's Vigie runtime.
func (repman *ReplicationManager) assistant() *assistantplugin.Runtime {
	repman.assistantState.once.Do(func() {
		repman.assistantState.rt = assistantplugin.New(assistantHost{repman})
	})
	return repman.assistantState.rt
}

// assistantSettingsChanged restarts the plugin with the new settings at the next question, and
// checks again at once whether it can run.
func (repman *ReplicationManager) assistantSettingsChanged() {
	repman.assistant().Restart()
}

// assistantHost is the instance, as the runtime sees it.
type assistantHost struct{ repman *ReplicationManager }

func (h assistantHost) Settings() assistantplugin.Settings {
	c := h.repman.Conf
	provider := c.AssistantLLMProvider
	if provider == "" {
		provider = assistantwire.WriterLocal
	}
	s := assistantplugin.Settings{Enabled: c.AssistantEnabled, Provider: provider, Endpoint: c.AssistantLLMEndpoint, Model: c.AssistantLLMModel}
	if provider != assistantwire.WriterLocal {
		s.APIKey = c.GetDecryptedValue("assistant-llm-api-key")
	}
	return s
}

// PluginDirs: where the back office delivers the plugins (<datadir>/plugins), then beside this
// binary (a package's or a dev build's), as every commercial executable is looked for.
func (h assistantHost) PluginDirs() []string {
	dirs := []string{filepath.Join(h.repman.Conf.WorkingDir, logplugin.PluginDirName)}
	if exe, err := os.Executable(); err == nil {
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			exe = real
		}
		dirs = append(dirs, filepath.Join(filepath.Dir(exe), "..", "plugins"))
	}
	return dirs
}

// VerifyPlugin checks the embedded signature with the instance's key; a refusal is WARN0206.
func (h assistantHost) VerifyPlugin(path string) error {
	key := h.repman.Conf.PluginSigningPublicKey
	if key == "" {
		return nil // no key set: a source build that verifies no plugin (WARN0207 says so)
	}
	if _, err := os.Stat(key); err != nil {
		return nil
	}
	err := logplugin.VerifyPluginSignature(path, filepath.Join(h.repman.Conf.ShareDir, "plugins"), key)
	cluster.NotePluginVerification(path, err)
	return err
}

// RefusePlugin records a refusal found after the signature (a manifest or a ready frame of another
// wire): WARN0206, naming both versions.
func (h assistantHost) RefusePlugin(path string, err error) {
	cluster.NotePluginVerification(path, err)
}

func (h assistantHost) Licensed() error {
	return config.CommercialPluginsLicensed(time.Now())
}

// DataDir: <datadir>/.pull-data/assistant, the clone of the data repository the -pull repository
// links (server_pull_data.go); on an instance without -pull, a copy of that repository put there.
func (h assistantHost) DataDir() string {
	return h.repman.pullDataDir(assistantwire.DataDirName)
}

func (h assistantHost) Logf(level int, format string, args ...any) {
	lvl := config.LvlInfo
	switch level {
	case assistantplugin.LvlErr:
		lvl = config.LvlErr
	case assistantplugin.LvlWarn:
		lvl = config.LvlWarn
	case assistantplugin.LvlDbg:
		lvl = config.LvlDbg
	}
	h.repman.LogModulePrintf(h.repman.Conf.Verbose, config.ConstLogModPlugin, lvl, format, args...)
}

// assistantAsk is what the API decided when the question was asked: the user's rights on the
// cluster, read again by Prepare when the worker reaches the question.
type assistantAsk struct {
	settings bool                         // the user reads the cluster's settings (its page's read, GET /api/clusters/{name})
	actions  []assistantwire.Action       // the actions of the open states the user may run, the flows offered
	pages    []string                     // the GUI pages the user may open (assistantwire.Pages)
	user     *assistantUserAsk            // a question asked without a selected cluster: the user's context
	notes    []string                     // what the program says with the answer (a form dropped by the question)
	fallback func() *assistantwire.Answer // the program's answer in place of a refusal, nil for a precise question
}

// Fallback is the program's answer in place of the documentation's refusal, when the question is
// not a precise one (assistantplugin.Fallbacker): built only then, never for an answered question.
func (a assistantAsk) Fallback() (assistantwire.Answer, bool) {
	if a.fallback == nil {
		return assistantwire.Answer{}, false
	}
	if fb := a.fallback(); fb != nil {
		return *fb, true
	}
	return assistantwire.Answer{}, false
}

// Prepare builds the ask: the redacted live state of the cluster and its open states, as facts, and
// for a question of the user's context the clusters the user sees, summarized now. Never a log line
// (F7), never a secret (F10).
func (h assistantHost) Prepare(q *assistantplugin.Request) (assistantwire.Ask, error) {
	a, _ := q.Host.(assistantAsk)
	ask := assistantwire.Ask{Actions: a.actions, Pages: a.pages, User: h.repman.assistantUser(a.user), Notes: a.notes}
	if q.Cluster == "" {
		return ask, nil // the user's context only
	}
	cl := h.repman.getClusterByName(q.Cluster)
	if cl == nil {
		return assistantwire.Ask{}, fmt.Errorf("cluster %s not found", q.Cluster)
	}
	ask.Live, ask.States = assistantLive(cl, q.Question, a.settings)
	return ask, nil
}

// assistantStates are the open states of a cluster, every domain the MCP alerts tool reads (HA,
// workload, security, schema), errors first, each in code order, at most assistantMaxStates.
func assistantStates(cl *cluster.Cluster) []assistantwire.State {
	out := assistantAllStates(cl)
	if len(out) > assistantMaxStates {
		out = out[:assistantMaxStates]
	}
	return out
}

// assistantAllStates are all the open states of a cluster, errors first, each in code order, each
// message verbatim, each once (two domains' machines may hold the same state).
func assistantAllStates(cl *cluster.Cluster) []assistantwire.State {
	var out []assistantwire.State
	seen := map[string]bool{}
	add := func(s assistantwire.State) {
		if key := s.Severity + "|" + s.Code + "|" + s.Message; !seen[key] {
			seen[key] = true
			out = append(out, s)
		}
	}
	for _, sm := range []*state.StateMachine{cl.GetStateMachine(), cl.WorkloadStateMachine, cl.SecurityStateMachine, cl.SchemaStateMachine} {
		if sm == nil {
			continue
		}
		for _, s := range sm.GetOpenErrors() {
			add(assistantwire.State{Code: s.ErrNumber, Severity: "ERROR", From: s.ErrFrom, Message: s.ErrDesc})
		}
		for _, s := range sm.GetOpenWarnings() {
			add(assistantwire.State{Code: s.ErrNumber, Severity: "WARNING", From: s.ErrFrom, Message: s.ErrDesc})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Severity != out[j].Severity {
			return out[i].Severity == "ERROR"
		}
		return out[i].Code < out[j].Code
	})
	return out
}

// assistantLive reads the live state of the cluster a question is about, as facts the plugin writes
// in its model's format: the topology, the settings the question names (when the user reads them),
// the servers and, for each, its replication channels that are not healthy (a thread stopped, an
// error, a delay), with the fields of SHOW SLAVE STATUS only, and the open states. Credentials
// never: no field of a server holds one here, and a setting the question names is left out when it
// is a secret (config.IsSecretSetting).
func assistantLive(cl *cluster.Cluster, question string, settings bool) (*assistantwire.Live, []assistantwire.State) {
	live := &assistantwire.Live{Topology: cl.GetTopology()}
	if settings {
		for _, kv := range assistantNamedSettings(cl, question) {
			live.Settings = append(live.Settings, assistantwire.Setting{Name: kv[0], Value: kv[1]})
		}
	}
	for i, s := range cl.GetServers() {
		if s == nil || i >= assistantMaxServers {
			continue
		}
		srv := assistantwire.Server{URL: s.URL, State: s.State}
		if s.DBVersion != nil {
			srv.Version = s.DBVersion.ToString()
		}
		for _, ss := range s.GetAllSlavesStatus() {
			r, healthy := assistantReplication(ss)
			if healthy || len(srv.Replication) >= assistantMaxChannels {
				continue
			}
			srv.Replication = append(srv.Replication, r)
		}
		live.Servers = append(live.Servers, srv)
	}
	return live, assistantStates(cl)
}

// assistantCut bounds an error message of the live context.
func assistantCut(s string) string {
	if len(s) <= assistantMaxError {
		return s
	}
	return strings.ToValidUTF8(s[:assistantMaxError], "") + " ..."
}

// assistantNamedSettings are the settings of the cluster whose names the question writes
// (failover-limit), with their values as the API serves them (masked), secrets left out.
func assistantNamedSettings(cl *cluster.Cluster, question string) [][2]string {
	doc, err := cl.GetConfigJSONForWire()
	if err != nil {
		return nil
	}
	var out [][2]string
	seen := map[string]bool{}
	for _, w := range strings.FieldsFunc(question, func(r rune) bool {
		return !(r == '-' || r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9')
	}) {
		w = strings.ToLower(strings.Trim(w, "-_"))
		if !strings.Contains(w, "-") || seen[w] {
			continue
		}
		seen[w] = true
		js, ok := config.SettingJSONKey(w)
		if !ok {
			continue
		}
		v := gjson.GetBytes(doc, js)
		if !v.Exists() || v.IsObject() || v.IsArray() {
			continue
		}
		if cl.Conf.IsSecretSetting(w, v.String()) || v.String() == config.SecretMask {
			continue
		}
		out = append(out, [2]string{w, v.String()})
		if len(out) >= 8 {
			break
		}
	}
	return out
}

// assistantActions are the actions of the cluster's open states the user may run, the buttons an
// answer may propose: today, starting the replication of a replica whose threads stopped.
func (repman *ReplicationManager) assistantActions(cl *cluster.Cluster, user string) []assistantwire.Action {
	var out []assistantwire.Action
	for _, s := range cl.GetServers() {
		if s == nil {
			continue
		}
		for _, ss := range s.GetAllSlavesStatus() {
			if ss.SlaveIORunning.String == "Yes" && ss.SlaveSQLRunning.String == "Yes" {
				continue
			}
			path := "/api/clusters/" + cl.Name + "/servers/" + s.Id + "/actions/start-slave"
			if !cl.IsURLPassACL(user, path, false) {
				continue
			}
			out = append(out, assistantwire.Action{Kind: assistantwire.ActionCall, Name: "server-start-slave",
				Label: "Start the replication of " + s.URL, Target: s.URL, Method: "POST", Path: path})
			break
		}
	}
	return out
}

// ProduceAssistantStates keeps the instance's Vigie states open, every tick (cheap: the runtime's
// last findings; a check of what changed runs in its own goroutine, never in the tick):
// GWARN034 while an enabled assistant whose plugin is delivered cannot answer, GWARN035 while
// questions are refused for a full queue that has not drained, GINF008 while the external provider
// fails and the local model answers for it.
func (repman *ReplicationManager) ProduceAssistantStates() {
	if !repman.Conf.AssistantEnabled {
		return
	}
	rt := repman.assistant()
	rt.Precheck()
	// without a licence, GWARN031 already names the commercial plugin not started: not twice
	if err := rt.CannotAnswer(); err != nil && !errors.Is(err, config.ErrNoCommercialLicence) {
		why := err.Error()
		if failed := repman.pullDataError(assistantwire.DataDirName); failed != "" && errors.Is(err, assistantplugin.ErrNoData) {
			why += " (its last clone failed: " + failed + ")"
		}
		repman.SetState(assistantCannotAnswerKey, state.State{ErrType: "WARNING", ErrKey: "GWARN034",
			ErrDesc: fmt.Sprintf(config.GlobalError["GWARN034"], why), ErrFrom: "PLUGIN"})
	}
	if n := rt.SustainedRefusals(); n > 0 {
		repman.SetState(assistantRefusedKey, state.State{ErrType: "WARNING", ErrKey: "GWARN035",
			ErrDesc: fmt.Sprintf(config.GlobalError["GWARN035"], n, int(assistantplugin.RefusalWindow/time.Minute), assistantplugin.QueueSize), ErrFrom: "PLUGIN"})
	}
	if f := rt.ProviderFailing(); f != "" {
		repman.SetState(assistantFallbackKey, state.State{ErrType: "INFO", ErrKey: "GINF008",
			ErrDesc: fmt.Sprintf(config.GlobalError["GINF008"], f), ErrFrom: "PLUGIN"})
	}
}
