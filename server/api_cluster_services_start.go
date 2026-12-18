// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"errors"
	"net/http"

	"github.com/gorilla/mux"
	"github.com/signal18/replication-manager/cluster"
)

// handlerMuxServicesStart starts the cluster's failed services.
// @Summary Start the services of a cluster
// @Description Starts, in the background and one after the other, every failed service of the cluster: the database servers (the master first), then the proxies, then the apps, each through its own start (as POST /api/clusters/{clusterName}/servers/{serverName}/actions/start, .../proxies/{proxyName}/actions/start and .../apps/{appName}/actions/start do). A service the caller may not start (its own start's grant: db-start, proxy-start, app-start), a server in maintenance or an app not provisioned is skipped, with why. Returns the plan at once; GET on this path gives each service's outcome. The MCP tool cluster-start does the same.
// @Tags ClusterProvision
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 202 {object} cluster.ServicesStart "The plan: each service pending, running or skipped"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "No cluster"
// @Failure 409 {object} cluster.ServicesStart "A start of the services is already running: its state"
// @Router /api/clusters/{clusterName}/services/actions/start [post]
func (repman *ReplicationManager) handlerMuxServicesStart(w http.ResponseWriter, r *http.Request) {
	cl := repman.getClusterByName(mux.Vars(r)["clusterName"])
	if cl == nil {
		http.Error(w, "No cluster", http.StatusNotFound)
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, cl); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}
	plan, err := cl.StartServices(repman.GetUserFromRequest(r), func(path string) bool {
		return repman.assistantCan(r, cl, http.MethodPost, "/api/clusters/"+cl.Name+path)
	})
	code := http.StatusAccepted
	if errors.Is(err, cluster.ErrServicesStartRunning) {
		code = http.StatusConflict
	}
	assistantJSON(w, code, plan)
}

// handlerMuxServicesStartStatus is the last start of the cluster's services.
// @Summary The last start of the services of a cluster
// @Description Who asked, when, and each service's outcome: pending, starting, started (its start returned without error: the monitor sees it come up), failed (with its error), skipped (with why), running (nothing to do).
// @Tags ClusterProvision
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {object} cluster.ServicesStart "The last start"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "No cluster, or no start of the services since the monitor started"
// @Router /api/clusters/{clusterName}/services/actions/start [get]
func (repman *ReplicationManager) handlerMuxServicesStartStatus(w http.ResponseWriter, r *http.Request) {
	cl := repman.getClusterByName(mux.Vars(r)["clusterName"])
	if cl == nil {
		http.Error(w, "No cluster", http.StatusNotFound)
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, cl); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}
	last, ok := cl.LastServicesStart()
	if !ok {
		http.Error(w, "No start of the services since the monitor started", http.StatusNotFound)
		return
	}
	assistantJSON(w, http.StatusOK, last)
}
