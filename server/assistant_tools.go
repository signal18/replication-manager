// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

// The ACTION part of Vigie's structured prompt (the v5 model): with each question about a cluster,
// the core sends the MCP tools this user may run on it. The model may only name one of them; a
// named one becomes a card to launch (ActionRun: the tool run in process as the user, only on the
// user's click, a destructive one only with its target's name typed), or the window of a creation
// (doc/implementation/cluster/ASSISTANT_PLUGIN.md, § The actions of a question, § Actions through MCP).

import (
	"net/http"
	"sort"

	"github.com/signal18/replication-manager/cluster"
	assistantwire "github.com/signal18/replication-manager/cluster/assistantplugin/wire"
	repmanmcp "github.com/signal18/replication-manager/mcp"
)

// assistantToolWindows are the tools whose creation has its own window in the GUI: offered as the
// flow that opens it, with its questions and its checks, never as a card.
var assistantToolWindows = map[string]bool{"cluster-create-child": true, "cluster-create-staging": true, "app-add": true}

// assistantToolActions are the MCP tools that change something on the cluster (ClusterActionTools)
// that this user may run there: the REST rule of the call each mirrors, as the MCP server checks it
// (AuthorizeMCP). A creation with its own window is a flow named by the tool (the window opens);
// every other tool is a card to launch, cluster_name prefilled (the arguments still missing are
// asked in the chat when the user fills the card).
func (repman *ReplicationManager) assistantToolActions(r *http.Request, cl *cluster.Cluster) []assistantwire.Action {
	tools := repmanmcp.ClusterActionTools()
	names := make([]string, 0, len(tools))
	for name := range tools {
		names = append(names, name)
	}
	sort.Strings(names)
	var out []assistantwire.Action
	for _, name := range names {
		if !repman.assistantCan(r, cl, http.MethodPost, "/api/clusters/"+cl.Name+tools[name]) {
			continue
		}
		if assistantToolWindows[name] {
			out = append(out, assistantwire.Action{Kind: assistantwire.ActionFlow, Name: name, Label: assistantToolLabel(name, cl.Name),
				Target: cl.Name})
			continue
		}
		if card := repman.assistantRunCard(cl, name, map[string]string{"cluster_name": cl.Name}, assistantToolLabel(name, cl.Name)); card != nil {
			out = append(out, *card)
		}
	}
	return out
}

// assistantToolLabel is the button of an MCP tool: the window it opens, else the cluster's page.
func assistantToolLabel(tool, clusterName string) string {
	switch tool {
	case "cluster-create-child":
		return "Create a child cluster of " + clusterName
	case "cluster-create-staging":
		return "Create a staging cluster of " + clusterName
	case "app-add":
		return "Create an app in " + clusterName
	}
	return "Run " + tool + " on " + clusterName
}

// assistantChildCreateAnswer answers a request to create a child or a staging cluster: it is created
// from its parent's page, in the window of the MCP tool (cluster-create-child,
// cluster-create-staging), so the answer is that window's button for the parent the request names,
// else the cluster selected, else each cluster of the user's where they may create one (at most 8).
func (repman *ReplicationManager) assistantChildCreateAnswer(r *http.Request, tool, question string, selected *cluster.Cluster,
	visible []*cluster.Cluster) assistantwire.Answer {
	what := map[string]string{"cluster-create-child": "A child cluster", "cluster-create-staging": "A staging cluster"}[tool]
	parents := visible
	if named, _ := assistantResolveCluster(question, visible); named != nil {
		parents = []*cluster.Cluster{named}
	} else if selected != nil {
		parents = []*cluster.Cluster{selected}
	}
	path := repmanmcp.ClusterActionTools()[tool]
	var acts []assistantwire.Action
	for _, p := range parents {
		if len(acts) == 8 {
			break
		}
		if p != nil && repman.assistantCan(r, p, http.MethodPost, "/api/clusters/"+p.Name+path) {
			acts = append(acts, assistantwire.Action{Kind: assistantwire.ActionFlow, Name: tool, Label: assistantToolLabel(tool, p.Name), Target: p.Name})
		}
	}
	switch {
	case len(acts) == 0 && len(parents) == 1:
		return assistantwire.Answer{Text: what + " of " + parents[0].Name + " is created from its page, with a right you do not have there."}
	case len(acts) == 0:
		return assistantwire.Answer{Text: what + " is created from its parent cluster's page, with a right none of your clusters gives you."}
	case len(acts) == 1:
		return assistantwire.Answer{Text: what + " of " + acts[0].Target + " is created from its page: the window opens with " + acts[0].Target + " as the parent, then you name the new cluster.", Actions: acts}
	}
	return assistantwire.Answer{Text: what + " is created from its parent cluster's page: pick the parent.", Actions: acts}
}
