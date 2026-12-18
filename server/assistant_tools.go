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
