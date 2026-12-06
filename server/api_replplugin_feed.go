// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"errors"
	"net/http"

	"github.com/signal18/replication-manager/cluster"
)

// The CDC feed of a source of another engine (CDC_SOURCES.md): its new initial load, and the
// removal of what it created on its source.

// ReplicationFeedDropResult is what a removal ran on the source.
type ReplicationFeedDropResult struct {
	Statements []string `json:"statements"`
}

// ReplicationStreamResetResult is the reset request of a stream.
type ReplicationStreamResetResult struct {
	Stream  string `json:"stream"`
	Request string `json:"request"`
}

// handlerMuxReplicationStreamReset restarts an S3 stream of the cluster's feed from zero.
// @Summary Restart an S3 CDC stream from zero
// @Description On the reader's cluster: the feed of the stream (all, or a table-mode index) stops and drops its position (its files and its row of replication_manager_schema.cdc_position on the master), and asks the publisher, in its subscriber object, to reset the stream. The publisher's replication-manager then deletes the stream's checkpoints and markers in the bucket (never the subscribers' objects) and starts its capture again from a new initial load (the source is only read); the feed starts again once the publisher's reset marker names the request (CINF0041 while it waits). Every step is logged.
// @Tags ClusterReplicationPlugins
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param streamName path string true "Stream: all, or an index of the feed"
// @Success 200 {object} ReplicationStreamResetResult
// @Failure 400 {string} string "Not an S3 feed"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "No such stream"
// @Router /api/clusters/{clusterName}/replication-plugin-actions/reset-stream/{streamName} [post]
func (repman *ReplicationManager) handlerMuxReplicationStreamReset(w http.ResponseWriter, r *http.Request) {
	repman.withResticCluster(w, r, false, func(mycluster *cluster.Cluster, vars map[string]string) {
		id, err := mycluster.ResetReplicationStream(vars["streamName"])
		if err != nil {
			writeReplFeedError(w, err)
			return
		}
		writeArchiveJSON(w, ReplicationStreamResetResult{Stream: vars["streamName"], Request: id})
	})
}

func writeReplFeedError(w http.ResponseWriter, err error) {
	if errors.Is(err, cluster.ErrNoReplicationPlugin) {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	http.Error(w, err.Error(), http.StatusBadRequest)
}

// handlerMuxReplicationPluginReinit restarts a feed from a new initial load.
// @Summary Start a CDC feed again from a new initial load
// @Description The rejoin of a feed whose source can no longer give its changes (ERR00140: its slot dropped at its bound, or lost): the plugin stops, its position and checkpoints are removed, and it starts again with a new initial load (its tables on the destination emptied, then copied from a new snapshot). What the feed created on the source is kept and replaced by the new initial load.
// @Tags ClusterReplicationPlugins
// @Produce plain
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param pluginName path string true "Plugin Name"
// @Success 200 {string} string "New initial load requested"
// @Failure 400 {string} string "Not a feed with a capture source"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "No such plugin"
// @Router /api/clusters/{clusterName}/replication-plugin-actions/reinit/{pluginName} [post]
func (repman *ReplicationManager) handlerMuxReplicationPluginReinit(w http.ResponseWriter, r *http.Request) {
	repman.withResticCluster(w, r, false, func(mycluster *cluster.Cluster, vars map[string]string) {
		if err := mycluster.ReinitReplicationPlugin(vars["pluginName"]); err != nil {
			writeReplFeedError(w, err)
			return
		}
		w.Write([]byte("New initial load requested"))
	})
}

// handlerMuxReplicationPluginDropSourceObjects removes what a feed created on its source.
// @Summary Remove what a CDC feed created on its source
// @Description With the feed switched off: its replication slot and its publication are dropped on the source, only those the feed created (its state lists them), never another. The statements run are returned and logged.
// @Tags ClusterReplicationPlugins
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param pluginName path string true "Plugin Name"
// @Success 200 {object} ReplicationFeedDropResult
// @Failure 400 {string} string "The feed is on, or created nothing"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "No such plugin"
// @Router /api/clusters/{clusterName}/replication-plugin-actions/drop-source-objects/{pluginName} [post]
func (repman *ReplicationManager) handlerMuxReplicationPluginDropSourceObjects(w http.ResponseWriter, r *http.Request) {
	repman.withResticCluster(w, r, false, func(mycluster *cluster.Cluster, vars map[string]string) {
		ran, err := mycluster.DropReplicationFeedSourceObjects(vars["pluginName"])
		if err != nil {
			writeReplFeedError(w, err)
			return
		}
		if ran == nil {
			ran = []string{}
		}
		writeArchiveJSON(w, ReplicationFeedDropResult{Statements: ran})
	})
}

// handlerMuxRotateSpiderLinks gives the Spider links of the cluster's index schemas new passwords.
// @Summary Rotate the passwords of the cluster's Spider links
// @Description On the child cluster's master, every connection key of the Spider links of its indexes' schemas (the fronts of S3, packed Aria and sliced indexes, the parallel views) gets a new password: under the named lock of each front reading through the key, its local account and its Spider server are made again, then those fronts are flushed, so none keeps the old password. The passwords are drawn on the target and never returned nor logged.
// @Tags ClusterReplicationPlugins
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {object} map[string][]string "The keys rotated, by schema"
// @Failure 400 {string} string "No master, or a PostgreSQL target"
// @Failure 403 {string} string "No valid ACL"
// @Router /api/clusters/{clusterName}/replication-plugin-actions/rotate-spider-links [post]
func (repman *ReplicationManager) handlerMuxRotateSpiderLinks(w http.ResponseWriter, r *http.Request) {
	repman.withResticCluster(w, r, false, func(mycluster *cluster.Cluster, vars map[string]string) {
		out, err := mycluster.RotateSpiderLinks()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeArchiveJSON(w, out)
	})
}
