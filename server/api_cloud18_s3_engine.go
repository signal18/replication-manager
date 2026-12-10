// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"context"
	"net/http"
	"time"

	"github.com/signal18/replication-manager/cluster"
)

// handlerMuxCloud18S3Engine gives the cluster's S3 engine a bucket of its own on the Cloud18 storage.
// @Summary Back the S3 engine with a bucket on the Cloud18 storage
// @Description With the credential replication-manager keeps for the account this instance is registered with (its STS keys on the Cloud18 storage), creates the bucket <sub>-dwh in that account's area, creates an access key of that account limited to the bucket (kept once and reused, encrypted at rest, never returned), stores it as the S3 provider cloud18-dwh and sets it as the S3 engine's provider (prov-db-s3-provider, the s3 db tag). The S3 engine reads its keys at start: a rolling restart loads it. The answer names the bucket and what was made, never a key.
// @Tags ClusterSettings
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {object} cluster.Cloud18S3EngineResult
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "The storage refused (its answer), or the instance is not registered to Cloud18"
// @Router /api/clusters/{clusterName}/settings/actions/cloud18-s3-engine [post]
func (repman *ReplicationManager) handlerMuxCloud18S3Engine(w http.ResponseWriter, r *http.Request) {
	repman.withResticCluster(w, r, false, func(mycluster *cluster.Cluster, vars map[string]string) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
		defer cancel()
		res, err := mycluster.SetupCloud18S3Engine(ctx)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeArchiveJSON(w, res)
	})
}
