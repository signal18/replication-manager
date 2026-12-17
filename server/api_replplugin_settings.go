// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/codegangsta/negroni"
	"github.com/gorilla/mux"
	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
)

// The settings of the replication plugins (REPLICATION_INTERFACE.md "Settings: per plugin"):
// one form per plugin, built from what its manifest declares, for every replication plugin.

func (repman *ReplicationManager) apiReplicationPluginSettingsHandler(router *mux.Router) {
	router.Handle("/api/clusters/{clusterName}/replication-plugin-settings", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxReplicationPluginSettings)),
	)).Methods("GET")
	router.Handle("/api/clusters/{clusterName}/replication-plugin-actions/set-settings/{pluginName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxReplicationPluginSetSettings)),
	)).Methods("POST")
}

// handlerMuxReplicationPluginSettings lists the replication plugins that declare settings.
// @Summary List the settings of the replication plugins
// @Description Every replication plugin of the cluster whose manifest declares settings (a native plugin's in replication-manager, a CDC plugin's in its binary's manifest), each with its settings (name, type, default, description) and the values the cluster holds for it (a secret never: only its name in secretsSet). pinned: a config file sets them, the API refuses a change.
// @Description Required grant: cluster-settings
// @Tags ClusterReplicationPlugins
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {object} cluster.ReplicationPluginSettingsList "The plugins and their settings"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/replication-plugin-settings [get]
func (repman *ReplicationManager) handlerMuxReplicationPluginSettings(w http.ResponseWriter, r *http.Request) {
	repman.withResticCluster(w, r, false, func(mycluster *cluster.Cluster, vars map[string]string) {
		writeArchiveJSON(w, mycluster.ReplicationPluginSettings())
	})
}

// handlerMuxReplicationPluginSetSettings sets the settings of a replication plugin.
// @Summary Set the settings of a replication plugin
// @Description Stores the settings the plugin's manifest declares, each checked against its type; unset removes settings (back to the manifest's default). A secret is encrypted with the replication-manager key before it is saved (refused without a key), never returned, and needs the global-settings grant too; an empty secret keeps the one held. A CDC plugin gets them at its next run in its environment (REPMAN_REPL_SETTING_<NAME>, a secret decrypted as REPMAN_REPL_SECRET_<NAME>); a native plugin's take effect at once. replication-manager stores them without knowing what they mean.
// @Description Required grant: cluster-settings (and global-settings for a secret)
// @Tags ClusterReplicationPlugins
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param pluginName path string true "Plugin Name"
// @Param body body cluster.ReplicationPluginSettingsSpec true "the settings"
// @Success 200 {object} cluster.ReplicationPluginSettingsList "The plugins and their settings after the change"
// @Failure 400 {string} string "Invalid setting"
// @Failure 403 {string} string "No valid ACL"
// @Failure 409 {string} string "The settings are set by a config file"
// @Failure 500 {string} string "No encryption key: a secret is never stored in clear"
// @Router /api/clusters/{clusterName}/replication-plugin-actions/set-settings/{pluginName} [post]
func (repman *ReplicationManager) handlerMuxReplicationPluginSetSettings(w http.ResponseWriter, r *http.Request) {
	repman.withResticCluster(w, r, false, func(mycluster *cluster.Cluster, vars map[string]string) {
		var spec cluster.ReplicationPluginSettingsSpec
		dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
		dec.DisallowUnknownFields() // a misspelled field is a 400, never a 200 that changes nothing
		if err := dec.Decode(&spec); err != nil {
			http.Error(w, "Error decoding request body: "+err.Error(), http.StatusBadRequest)
			return
		}
		plugin := vars["pluginName"]
		if mycluster.ReplicationPluginSettingHasSecret(plugin, spec) {
			if u, ok := repman.requestACLUser(r, mycluster); !ok || !u.Grants[config.GrantGlobalSettings] {
				http.Error(w, "No valid ACL: a plugin secret needs the global-settings grant", http.StatusForbidden)
				return
			}
		}
		if err := mycluster.SetReplicationPluginSettings(plugin, spec); err != nil {
			switch {
			case errors.Is(err, cluster.ErrReplPluginSettingsPinned):
				http.Error(w, err.Error(), http.StatusConflict)
			case errors.Is(err, config.ErrReplSecretNoKey):
				http.Error(w, err.Error(), http.StatusInternalServerError)
			default:
				http.Error(w, err.Error(), http.StatusBadRequest)
			}
			return
		}
		writeArchiveJSON(w, mycluster.ReplicationPluginSettings())
	})
}
