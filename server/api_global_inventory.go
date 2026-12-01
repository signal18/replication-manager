// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"encoding/json"
	"net/http"

	"github.com/signal18/replication-manager/cluster"
)

// handlerMuxGlobalInventory returns every monitored object (database servers, proxies, apps,
// CDC links) of the clusters the caller may see, one flat row each: the Inventory tab of the
// instance view (#1843). Visibility is the cluster list's (/api/clusters): a cluster is listed
// when the caller is a user of it (IsValidClusterACL), whatever its grants, since the cluster
// page already shows these objects to any of its users. A cluster-scoped API token sees no
// row, as on the cluster list. No credential is in a row (cluster.InventoryItem).
// Each row names the orchestrator agent it runs on (Agent), with the agent's OS, cores and
// memory when the cluster's agent list has them (the data any user of the cluster already gets).
//
// @Summary Inventory of the monitored objects
// @Description Returns one row per database server, proxy, app and CDC link of every cluster the caller can see: cluster, kind, name, host, port, engine, version, state, provisioned CPU/memory/disk, orchestrator, node and tags.
// @Tags Global
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Success 200 {array} cluster.InventoryItem "The inventory rows"
// @Failure 401 {string} string "Unauthenticated resource"
// @Failure 500 {string} string "Encoding error"
// @Router /api/global/inventory [get]
func (repman *ReplicationManager) handlerMuxGlobalInventory(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if ok, err := repman.isValidRequest(r); !ok {
		http.Error(w, "Unauthenticated resource: "+err.Error(), http.StatusUnauthorized)
		return
	}
	token, isToken := repman.parseAPITokenFromRequest(r)
	items := []cluster.InventoryItem{}
	for _, cl := range repman.sortedClusters() {
		// a token out of scope is skipped quietly: this endpoint is polled, and the
		// denial is expected, not a security event
		if isToken && !tokenURLInScope(token, cl, r.URL.Path) {
			continue
		}
		if valid, _ := repman.IsValidClusterACL(r, cl); !valid {
			continue
		}
		items = append(items, cl.GetInventory()...)
	}
	// a child cluster's server listed by its parent: its agent as its own cluster reports it
	cluster.ResolveInventoryAgents(items, repman.getClusterByName)
	out, err := json.Marshal(items)
	if err != nil {
		http.Error(w, "Encoding error: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(out)
}
