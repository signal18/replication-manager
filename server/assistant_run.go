// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster"
	assistantwire "github.com/signal18/replication-manager/cluster/assistantplugin/wire"
	repmanmcp "github.com/signal18/replication-manager/mcp"
)

// Actions through MCP (ASSISTANT_PLUGIN.md § Actions through MCP): what Vigie launches is an MCP
// tool of this instance, run in process under the user's MCP identity, through the tool's own ACL
// and handler, logged as every acting tool call. Nothing here acts by itself: a card (ActionRun)
// waits for the user's click, a destructive tool (its MCP destructiveHint) for the target's name.

// assistantTools is the MCP tools Vigie launches: the running MCP server's, else a registry of its
// own built once (the same tools, handlers and ACL, no transport).
func (repman *ReplicationManager) assistantTools() *repmanmcp.MCPServer {
	repman.mcpMutex.Lock()
	srv := repman.mcpServer
	repman.mcpMutex.Unlock()
	if srv != nil {
		return srv
	}
	repman.assistantState.toolsOnce.Do(func() {
		repman.assistantState.tools = repmanmcp.NewMCPServer(repman, repman.Conf, repman.Logrus)
	})
	return repman.assistantState.tools
}

// assistantRunTarget is the name a destructive tool's card asks to type: its most specific target.
func assistantRunTarget(args map[string]string) string {
	for _, k := range []string{"app_name", "proxy_name", "server_name", "index_name", "link_id", "cluster_name"} {
		if v := args[k]; v != "" {
			return v
		}
	}
	return ""
}

// assistantMayRunTool: the user may call the tool on the cluster with these arguments: the REST
// rule of the call it mirrors, as its ACL checks it.
func (repman *ReplicationManager) assistantMayRunTool(r *http.Request, cl *cluster.Cluster, tool string, args map[string]string) bool {
	url, ok := repmanmcp.ToolURL(tool, cl.Name, args)
	return ok && repman.assistantCan(r, cl, http.MethodPost, url)
}

// assistantRunCard is the card of a tool call: its first sentence as what it does, its MCP hints,
// the required arguments still missing (then Fill starts their questions); nil for an unknown tool.
func (repman *ReplicationManager) assistantRunCard(cl *cluster.Cluster, tool string, args map[string]string, label string) *assistantwire.Action {
	info, ok := repman.assistantTools().Tool(tool)
	if !ok {
		return nil
	}
	run := &assistantwire.RunAction{Tool: tool, Arguments: args, Effect: assistantFirstSentence(info.Description), Destructive: info.Destructive}
	for _, name := range info.Required {
		if args[name] == "" {
			run.Missing = append(run.Missing, name)
		}
	}
	if len(run.Missing) > 0 {
		run.Fill = "run " + tool + " on " + cl.Name
	} else if run.Destructive {
		run.Confirm = assistantRunTarget(args)
	}
	if tool == "cluster-start" || tool == "cluster-stop" {
		run.Follow = "get-cluster-services"
	}
	return &assistantwire.Action{Kind: assistantwire.ActionRun, Name: tool, Label: label, Target: cl.Name, Run: run}
}

// assistantRunAction is the card of a tool for this user on this cluster: nil when the tool does
// not exist or the user may not call it.
func (repman *ReplicationManager) assistantRunAction(r *http.Request, cl *cluster.Cluster, tool string, args map[string]string, label string) *assistantwire.Action {
	if !repman.assistantMayRunTool(r, cl, tool, args) {
		return nil
	}
	return repman.assistantRunCard(cl, tool, args, label)
}

// assistantFirstSentence is a tool description's first sentence.
func assistantFirstSentence(s string) string {
	if i := strings.Index(s, ". "); i > 0 {
		return s[:i+1]
	}
	return strings.TrimRight(s, ".") + "."
}

// assistantRunRequestRe: the message a card's Fill sends, "run <tool> on <cluster>".
var assistantRunRequestRe = regexp.MustCompile(`^run ([a-z0-9-]+) on ([A-Za-z0-9_.-]+)$`)

// assistantServicesRequestRe: a request to start or stop a cluster's services (folded): "start the
// services of dev4", "démarre les services de dev4", "arrête le cluster dev4", "stop cluster dev4".
var assistantServicesRequestRe = regexp.MustCompile(`^\s*((please|stp|svp)\s+)?(start|restart|demarre[rz]?|lance[rz]?|relance[rz]?|stop|stoppe[rz]?|arrete[rz]?)\s+` +
	`((the|les|le|all|tous|toutes)\s+)*(services?|serveurs?|cluster)\b(\s+(of|de|du|des|on|sur|in))?\s+(.+?)\s*[.!?]*\s*$`)

// assistantServicesRequestOf reads a request to start or stop a cluster's services: the tool
// (cluster-start, cluster-stop) and the cluster it names.
func assistantServicesRequestOf(question string, visible []*cluster.Cluster) (tool string, target *cluster.Cluster, ok bool) {
	m := assistantServicesRequestRe.FindStringSubmatch(assistantFold.Replace(strings.ToLower(question)))
	if m == nil {
		return "", nil, false
	}
	tool = "cluster-start"
	if verb := m[3]; strings.HasPrefix(verb, "stop") || strings.HasPrefix(verb, "arret") {
		tool = "cluster-stop"
	}
	target, _ = assistantResolveCluster(strings.Fields(m[len(m)-1])[0], visible)
	return tool, target, target != nil
}

// assistantToolFormStart asks, in the chat, the required arguments a tool's card is missing, each
// with its list when it is one of the cluster's (a server, a proxy, an app); the last answer gives
// the card to run.
func (repman *ReplicationManager) assistantToolFormStart(r *http.Request, user, tool string, cl *cluster.Cluster, now time.Time) assistantwire.Answer {
	args := map[string]string{"cluster_name": cl.Name}
	if !repman.assistantMayRunTool(r, cl, tool, args) {
		return assistantwire.Answer{Text: "You may not use " + tool + " on " + cl.Name + "."}
	}
	info, ok := repman.assistantTools().Tool(tool)
	if !ok {
		return assistantwire.Answer{Text: "There is no tool " + tool + "."}
	}
	def := &assistantFormDef{Window: tool}
	for _, name := range info.Required {
		if args[name] != "" {
			continue
		}
		field := assistantFormField{Name: name, Label: name, Required: true, RequiredMessage: name + " is required",
			Question: assistantOr(strings.TrimRight(info.Params[name], "."), name) + "?"}
		switch name {
		case "server_name":
			field.Choices = "servers"
		case "proxy_name":
			field.Choices = "proxies"
		case "app_name":
			field.Choices = "apps"
		}
		def.Fields = append(def.Fields, field)
	}
	f := &assistantForm{form: "tool", cluster: cl.Name, values: map[string]string{}, def: def, tool: tool, args: args}
	if len(def.Fields) == 0 {
		return assistantwire.Answer{Text: "Ready.", Actions: []assistantwire.Action{*repman.assistantRunCard(cl, tool, args, assistantToolLabel(tool, cl.Name))}}
	}
	repman.assistantForms().put(user, f, now)
	return repman.assistantFormQuestion(r, f, assistantFirstSentence(info.Description)+" A few questions first.", false, nil)
}

// assistantToolFormDone is the card of a tool once its arguments are answered.
func (repman *ReplicationManager) assistantToolFormDone(f *assistantForm) assistantwire.Answer {
	cl := repman.getClusterByName(f.cluster)
	if cl == nil {
		return assistantwire.Answer{Text: "The cluster " + f.cluster + " is no longer there."}
	}
	args := map[string]string{}
	for k, v := range f.args {
		args[k] = v
	}
	var parts []string
	for _, field := range f.def.Fields {
		args[field.Name] = f.values[field.Name]
		parts = append(parts, field.Name+" "+f.values[field.Name])
	}
	card := repman.assistantRunCard(cl, f.tool, args, assistantToolLabel(f.tool, cl.Name))
	if card == nil {
		return assistantwire.Answer{Text: "There is no tool " + f.tool + "."}
	}
	return assistantwire.Answer{Text: "Ready: " + f.tool + " with " + strings.Join(parts, ", ") + ". Nothing runs until you click Run.",
		Actions: []assistantwire.Action{*card}}
}

// assistantUnitChoices are the cluster's servers, proxies or apps, as a field's list.
func assistantUnitChoices(cl *cluster.Cluster, kind string) []assistantChoice {
	var out []assistantChoice
	switch kind {
	case "servers":
		for _, s := range cl.GetServers() {
			if s != nil {
				out = append(out, assistantChoice{Name: s.URL + " (" + s.State + ")", Value: s.URL})
			}
		}
	case "proxies":
		for _, p := range cl.GetProxies() {
			if p != nil {
				out = append(out, assistantChoice{Name: p.GetURL() + " (" + p.GetState() + ")", Value: p.GetId()})
			}
		}
	case "apps":
		for _, a := range cl.GetAppsCopy() {
			if a != nil {
				out = append(out, assistantChoice{Name: a.Name + " (" + a.State + ")", Value: a.Name})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Value < out[j].Value })
	return out
}

// AssistantRunRequest is the body of a run: an MCP tool, its arguments and, for a destructive tool,
// the name of its target typed by the user.
type AssistantRunRequest struct {
	Tool      string            `json:"tool"`
	Arguments map[string]string `json:"arguments"`
	Confirm   string            `json:"confirm,omitempty"`
}

// AssistantRunResult is what a run returns: whether the tool succeeded, and its result's text (JSON
// for most tools) or why it refused.
type AssistantRunResult struct {
	OK   bool   `json:"ok"`
	Text string `json:"text"`
}

// handlerMuxAssistantRun launches an MCP tool for the signed-in user (Vigie's Run button).
// @Summary Run an MCP tool as the signed-in user (Vigie's cards)
// @Description Runs an MCP tool of this instance in process, as the signed-in user the way the REST API takes the session (its login, or its API token with the token's scope): mcp-server-auth, the MCP server's policy for its own clients, does not apply. The tool's own ACL (the REST rule of the call it mirrors) is always checked, the tool runs its own handler, and the call is logged in the cluster's log. A tool whose MCP destructiveHint is true needs confirm, the name of its target (its app, proxy, server or cluster); one that names no target is refused. Nothing else runs.
// @Tags Assistant
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param body body AssistantRunRequest true "The tool and its arguments"
// @Success 200 {object} AssistantRunResult "The tool's result, ok false when it refused or failed"
// @Failure 400 {string} string "A destructive tool without its target's name typed or with no target, or a body that does not decode"
// @Failure 401 {string} string "Not signed in"
// @Failure 403 {string} string "An API token invalid, revoked or expired, or a session that names no user"
// @Failure 404 {string} string "No such tool"
// @Router /api/assistant/actions/run [post]
func (repman *ReplicationManager) handlerMuxAssistantRun(w http.ResponseWriter, r *http.Request) {
	if repman.GetUserFromRequest(r) == "" {
		http.Error(w, "Not signed in", http.StatusUnauthorized)
		return
	}
	var body AssistantRunRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		http.Error(w, "Body does not decode: "+err.Error(), http.StatusBadRequest)
		return
	}
	tools := repman.assistantTools()
	info, ok := tools.Tool(body.Tool)
	if !ok {
		http.Error(w, "No tool "+body.Tool, http.StatusNotFound)
		return
	}
	if target := assistantRunTarget(body.Arguments); info.Destructive && target == "" {
		// the typed name is the safeguard of a destructive tool: one that names no target is run
		// from its page, never from a card
		http.Error(w, body.Tool+" is destructive and names no target to confirm: run it from its page", http.StatusBadRequest)
		return
	} else if info.Destructive && strings.TrimSpace(body.Confirm) != target {
		http.Error(w, body.Tool+" is destructive: type "+target+" to confirm", http.StatusBadRequest)
		return
	}
	// the session's user, as the REST API takes it: the MCP's own client policy (mcp-server-auth)
	// governs the MCP's clients, not the GUI (principalOf)
	p, err := repman.principalOf(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	args := make(map[string]any, len(body.Arguments))
	for k, v := range body.Arguments {
		args[k] = v
	}
	// the tool's work outlives the request (a start runs in the background): never cancelled with it
	res, err := tools.CallToolAs(context.WithoutCancel(r.Context()), p, body.Tool, args)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	assistantJSON(w, http.StatusOK, AssistantRunResult{OK: !res.IsError, Text: repmanmcp.ResultText(res)})
}
