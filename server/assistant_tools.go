// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

// The ACTION part of Vigie's structured prompt (the v5 model): with each question about a cluster,
// the core sends the MCP tools this user may run on it, each as the page or window the GUI opens
// for it. The model may only name one of them; a named one becomes a button, and nothing is ever
// run from the chat: the user acts in the page or window, with its own confirmations
// (doc/implementation/cluster/ASSISTANT_PLUGIN.md, § The actions of a question).

import (
	"net/http"
	"sort"

	"github.com/signal18/replication-manager/cluster"
	assistantwire "github.com/signal18/replication-manager/cluster/assistantplugin/wire"
	repmanmcp "github.com/signal18/replication-manager/mcp"
)

// assistantToolActions are the MCP tools that change something on the cluster (ClusterActionTools)
// that this user may run there: the REST rule of the call each mirrors, as the MCP server checks it
// (AuthorizeMCP). Each is offered as a flow named by the tool, Target the cluster: the GUI opens
// its window (a child or staging cluster, an app) or the cluster's page.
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
		out = append(out, assistantwire.Action{Kind: assistantwire.ActionFlow, Name: name, Label: assistantToolLabel(name, cl.Name),
			Target: cl.Name})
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
	return "Open " + clusterName + " (" + tool + ")"
}
