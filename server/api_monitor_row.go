// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/codegangsta/negroni"
	"github.com/gorilla/mux"
	"github.com/signal18/replication-manager/cluster"
)

// The rows of the servers table (MONITOR_PLUGIN.md, "The row of a monitored object") and the
// actions a row's menu adds: one link's stop, start, skip and reset of its positions, one index's
// reload, an app's reload.
func (repman *ReplicationManager) apiMonitorRowHandlers(router *mux.Router) {
	router.Handle("/api/clusters/{clusterName}/topology/rows", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxMonitorRows)),
	)).Methods(http.MethodGet)
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/replication-link-actions/{linkName}/{action}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerReplicationLinkAction)),
	)).Methods(http.MethodPost)
	router.Handle("/api/clusters/{clusterName}/replication-plugin-index-actions/reload/{indexName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxReplicationPluginIndexReload)),
	)).Methods(http.MethodPost)
	router.Handle("/api/clusters/{clusterName}/apps/{appName}/actions/reload", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxAppReload)),
	)).Methods(http.MethodPost)
}

// handlerMuxMonitorRows returns the rows of the cluster's servers table.
// @Summary Rows of the servers table of a cluster
// @Description One row per monitored object (its servers, its children's masters, its CDC links, its product-monitored apps) and one per replication link into them from a parent, in the table's order, each in the one shape the GUI renders (cluster.MonitorRow): its logo (product, flavor), its badge (role, suffix, state), the row it hangs from, its replication columns, the actions of its menu. Read only, as topology/servers.
// @Tags ClusterTopology
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {array} cluster.MonitorRow
// @Failure 403 {string} string "this API token is not scoped to the cluster"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/topology/rows [get]
func (repman *ReplicationManager) handlerMuxMonitorRows(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(mycluster.MonitorRows()); err != nil {
		http.Error(w, "Encoding error", http.StatusInternalServerError)
	}
}

// handlerMuxServerReplicationLinkAction runs an action on ONE replication link of a server.
// @Summary Stop, start, skip an event or reset the positions of one replication link
// @Description Acts on the link named linkName of the server (its name there: a native channel, "default" for the unnamed one; a CDC link cdc:<feed>, e.g. cdc:index-sales), never on its other links, through its plugin (law T27: the link is kept). stop: STOP SLAVE '<channel>' (a CDC link: its process disabled); start: START SLAVE '<channel>' (enabled); skip-event: stop, skip the next event of its apply, start; reset-positions: stop, then RESET SLAVE '<channel>' without ALL, left stopped. A stop or a reset opens WARN0352 naming the server, the channel, what was done and by whom until the link runs again; a failure answers an error and opens WARN0373. Answers the statements run.
// @Tags DatabaseReplication
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param linkName path string true "Link name on the server (default: the unnamed channel)"
// @Param action path string true "Action" Enums(stop, start, skip-event, reset-positions)
// @Success 200 {object} map[string]string "the statements run"
// @Failure 400 {string} string "No such link, or an action its plugin does not support"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found, Server Not Found, or the action failed"
// @Router /api/clusters/{clusterName}/servers/{serverName}/replication-link-actions/{linkName}/{action} [post]
func (repman *ReplicationManager) handlerMuxServerReplicationLinkAction(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "Cluster Not Found", http.StatusInternalServerError)
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}
	node := mycluster.GetServerFromName(vars["serverName"])
	if node == nil && mycluster.GetAppFromName(vars["serverName"]) != nil {
		// a link shown on an app's row (a CDC feed into the app): acted on through the cluster's
		// master, which records the change
		node = mycluster.GetMaster()
	}
	if node == nil {
		http.Error(w, "Server Not Found", http.StatusInternalServerError)
		return
	}
	link := vars["linkName"]
	if link == "default" && node.Replications.Named("default") == nil {
		link = ""
	}
	logs, err := node.ReplicationLinkAction(link, vars["action"])
	if errors.Is(err, cluster.ErrNoSuchLink) || errors.Is(err, cluster.ErrReplicationNotSupported) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeArchiveJSON(w, map[string]string{"link": vars["linkName"], "action": vars["action"], "statements": logs})
}

// handlerMuxReplicationPluginIndexReload reloads one index from its source.
// @Summary Reload one index of the denormalize mode from its source
// @Description The index keeps its definition and its link (T27); its process is held, its position, checkpoints and CDC work tables purged, and its next init empties its table and fills it again from its source. WARN0352 on the master says the index is reloading until its link runs again.
// @Tags ClusterReplicationPlugins
// @Produce plain
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param indexName path string true "Index Name"
// @Success 200 {string} string "Index reload requested"
// @Failure 400 {string} string "Unknown index, or an index with no process yet"
// @Failure 403 {string} string "No valid ACL"
// @Failure 409 {string} string "The list is set by a config file"
// @Router /api/clusters/{clusterName}/replication-plugin-index-actions/reload/{indexName} [post]
func (repman *ReplicationManager) handlerMuxReplicationPluginIndexReload(w http.ResponseWriter, r *http.Request) {
	repman.withResticCluster(w, r, false, func(mycluster *cluster.Cluster, vars map[string]string) {
		if err := mycluster.ReloadReplicationPluginIndex(vars["indexName"]); err != nil {
			writeReplPluginIndexError(w, err)
			return
		}
		w.Write([]byte("Index reload requested"))
	})
}

// handlerMuxAppReload makes a running app reload its configuration.
// @Summary Reload an app's configuration
// @Description Runs the app's reload command (its template's APP_RELOAD_COMMAND), on each of its instances, through its orchestrator: the step a live resize ends with (OpenSVC: its service's task#reload). An app whose template has no reload command, or whose service has no reload task yet (update-opensvc-template adds it), answers 400; an orchestrator without one answers 501.
// @Tags App
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param appName path string true "App Name"
// @Success 200 {object} map[string]string "Reload done"
// @Failure 400 {object} map[string]string "No reload command, or no reload task in its service yet"
// @Failure 403 {object} map[string]string "No valid ACL"
// @Failure 404 {object} map[string]string "Cluster or app not found"
// @Failure 501 {object} map[string]string "Its orchestrator has no reload"
// @Failure 500 {object} map[string]string "The reload failed"
// @Router /api/clusters/{clusterName}/apps/{appName}/actions/reload [post]
func (repman *ReplicationManager) handlerMuxAppReload(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Content-Type", "application/json")
	vars := mux.Vars(r)
	answer := func(code int, msg string) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
	}
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		answer(http.StatusNotFound, "Cluster Not Found")
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		answer(http.StatusForbidden, "No valid ACL")
		return
	}
	app := mycluster.GetAppFromName(vars["appName"])
	if app == nil {
		answer(http.StatusNotFound, "App Not Found")
		return
	}
	err := mycluster.Orchestrator().ReloadAppService(app)
	switch {
	case errors.Is(err, cluster.ErrAppNoReload), errors.Is(err, cluster.ErrAppNoReloadTask):
		answer(http.StatusBadRequest, "App "+app.Name+": "+err.Error())
	case errors.Is(err, cluster.ErrOrchestratorNotSupported):
		answer(http.StatusNotImplemented, err.Error())
	case err != nil:
		answer(http.StatusInternalServerError, err.Error())
	default:
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "App " + app.Name + " reloaded"})
	}
}
