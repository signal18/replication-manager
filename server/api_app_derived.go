// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"encoding/json"
	"net/http"

	"github.com/gorilla/mux"
)

// @Summary List the cluster's members as derived apps
// @Description The cluster's database servers and proxies shown as apps, derived at read time from the cluster's config (APP_CONFIG_SECTION.md): implicit template rdbms/<flavor> or proxy/<type>, monitor mode rdbms or proxy, the plan (DBU from prov-db-*, the cluster plan winning over any template size; APU from prov-proxy-*) with its consumption from the ledger, the cluster defaults each member inherits and what it overrides. Read-only: never written, never in the app list, never checked by the apps' loop; the servers and proxies stay monitored by their own monitors.
// @Tags Apps
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {array} cluster.DerivedApp "derived apps"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/topology/derived-apps [get]
func (repman *ReplicationManager) handlerMuxDerivedApps(w http.ResponseWriter, r *http.Request) {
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
	if err := json.NewEncoder(w).Encode(mycluster.DerivedApps()); err != nil {
		http.Error(w, "Encoding error", http.StatusInternalServerError)
	}
}
