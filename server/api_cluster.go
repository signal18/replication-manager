// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Author: Stephane Varoqui  <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package server

import (
	"bytes"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/codegangsta/negroni"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/gorilla/mux"
	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/plugins/logs"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/dockerhelper"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/releases"
	"github.com/signal18/replication-manager/utils/s18log"
	"github.com/signal18/replication-manager/utils/splitdump"
)

type LogLevelEnum string

type PoolOption struct {
	Value  string `json:"value"`
	Name   string `json:"name"`
	Shared bool   `json:"shared"`
}

const (
	LogLevelErr   LogLevelEnum = "ERROR"
	LogLevelWarn  LogLevelEnum = "WARN"
	LogLevelInfo  LogLevelEnum = "INFO"
	LogLevelDebug LogLevelEnum = "DEBUG"
)

func (repman *ReplicationManager) apiClusterUnprotectedHandler(router *mux.Router) {
	router.Handle("/api/clusters/{clusterName}/status", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterStatus)),
	))
	router.Handle("/api/clusters/{clusterName}/health", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterHealth)),
	))

	router.Handle("/api/clusters/{clusterName}/jobs-log-level/{task}/{level}", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterCheckJobLogLevel)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/master-physical-backup", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterMasterPhysicalBackup)),
	))
	router.Handle("/api/clusters/{clusterName}/is-in-errstate/{errstate}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterIsInErrState)),
	))

}

func (repman *ReplicationManager) apiClusterProtectedHandler(router *mux.Router) {

	router.Handle("/api/clusters/{clusterName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxCluster)),
	))

	router.Handle("/api/clusters/{clusterName}/opensvc-gateway", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterGatewayServiceNodes)),
	))

	router.Handle("/api/clusters/{clusterName}/opensvc-stats", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterOpenSVCDaemonStatus)),
	))

	router.Handle("/api/clusters/{clusterName}/opensvc-pools", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterOpenSVCPoolList)),
	))

	router.Handle("/api/clusters/{clusterName}/kube-storage-classes", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterKubeStorageClassList)),
	))

	//PROTECTED ENDPOINTS FOR CLUSTERS ACTIONS
	router.Handle("/api/clusters/{clusterName}/settings", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterSettings)),
	))

	router.Handle("/api/clusters/{clusterName}/plugins", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterPlugins)),
	))
	router.Handle("/api/clusters/{clusterName}/plugins/reload", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterPluginsReload)),
	))

	router.Handle("/api/clusters/{clusterName}/tags", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterTags)),
	))

	router.Handle("/api/clusters/{clusterName}/jobs", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterGetJobEntries)),
	))

	router.Handle("/api/clusters/{clusterName}/backups", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterBackups)),
	))

	router.Handle("/api/clusters/{clusterName}/backups/stats", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterBackupStat)),
	))

	router.Handle("/api/clusters/{clusterName}/backups/reconcile", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterBackupReconcile)),
	))

	router.Handle("/api/clusters/{clusterName}/backups/verification-server", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterBackupVerificationServer)),
	)).Methods(http.MethodGet)

	router.Handle("/api/clusters/{clusterName}/backups/verification-server/mark", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterBackupVerificationServerMark)),
	)).Methods(http.MethodPost)

	router.Handle("/api/clusters/{clusterName}/backups/discover", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterBackupDiscover)),
	)).Methods(http.MethodPost)

	router.Handle("/api/clusters/{clusterName}/backups/binlog-copies", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterBinlogCopies)),
	)).Methods(http.MethodGet)
	router.Handle("/api/clusters/{clusterName}/backups/candidates", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterBackupCandidates)),
	)).Methods(http.MethodGet)

	router.Handle("/api/clusters/{clusterName}/backups/register", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterBackupRegister)),
	)).Methods(http.MethodPost)

	router.Handle("/api/clusters/{clusterName}/backups/{backupID}/register", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterBackupRegisterChange)),
	)).Methods(http.MethodPost)

	router.Handle("/api/clusters/{clusterName}/backups/{backupID}/archive", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterBackupArchive)),
	)).Methods(http.MethodPost)

	router.Handle("/api/clusters/{clusterName}/backups/{backupID}/unregister", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterBackupUnregister)),
	)).Methods(http.MethodPost)

	router.Handle("/api/clusters/{clusterName}/backups/{backupID}/delete", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterBackupDelete)),
	))

	router.Handle("/api/clusters/{clusterName}/backups/{backupID}/verify", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterBackupVerifyDefault)),
	)).Methods(http.MethodPost)

	router.Handle("/api/clusters/{clusterName}/backups/{backupID}/verify/{level}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterBackupVerifyLevel)),
	)).Methods(http.MethodPost)

	router.Handle("/api/clusters/{clusterName}/terminals", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerGetTerminalSessionList)),
	))

	router.Handle("/api/clusters/{clusterName}/restic/snapshots", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterSnapshots)),
	))

	router.Handle("/api/clusters/{clusterName}/restic/stats", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterSnapshotStat)),
	))

	router.Handle("/api/clusters/{clusterName}/restic/fetch", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxResticFetch)),
	))

	router.Handle("/api/clusters/{clusterName}/restic/purge/{snapshotID}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxResticPurge)),
	))

	router.Handle("/api/clusters/{clusterName}/restic/unlock", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxResticUnlock)),
	))

	router.Handle("/api/clusters/{clusterName}/restic/unlock/{force}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxResticUnlock)),
	))

	router.Handle("/api/clusters/{clusterName}/restic/check-config", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxResticCheckConfig)),
	))

	// the indexes of an analytic child's denormalize mode (CDC_CORE.md "Denormalize")
	// the S3 CDC stream ends of the cluster, read only (#2473)
	router.Handle("/api/clusters/{clusterName}/replication-plugin-stream", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxReplicationPluginStream)),
	))
	router.Handle("/api/clusters/{clusterName}/replication-plugin-index-list", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxReplicationPluginIndexList)),
	))
	router.Handle("/api/clusters/{clusterName}/replication-plugin-index-actions/put", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxReplicationPluginIndexPut)),
	)).Methods(http.MethodPost)
	router.Handle("/api/clusters/{clusterName}/replication-plugin-index-actions/remove/{indexName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxReplicationPluginIndexRemove)),
	)).Methods(http.MethodPost)
	// the CDC feed of a source of another engine (CDC_SOURCES.md)
	router.Handle("/api/clusters/{clusterName}/replication-plugin-actions/reinit/{pluginName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxReplicationPluginReinit)),
	)).Methods(http.MethodPost)
	router.Handle("/api/clusters/{clusterName}/settings/actions/cloud18-s3-engine", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxCloud18S3Engine)),
	)).Methods(http.MethodPost)
	router.Handle("/api/clusters/{clusterName}/cdc-links/{linkId}/actions/{action}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxCDCLinkAction)),
	)).Methods(http.MethodPost)
	router.Handle("/api/clusters/{clusterName}/replication-plugin-actions/rotate-spider-links", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxRotateSpiderLinks)),
	)).Methods(http.MethodPost)
	router.Handle("/api/clusters/{clusterName}/replication-plugin-actions/reset-stream/{streamName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxReplicationStreamReset)),
	)).Methods(http.MethodPost)
	router.Handle("/api/clusters/{clusterName}/replication-plugin-actions/drop-source-objects/{pluginName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxReplicationPluginDropSourceObjects)),
	)).Methods(http.MethodPost)

	// credential store entries: the vault entries (#2227)
	router.Handle("/api/clusters/{clusterName}/secret-kv-list", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSecretKvList)),
	))
	router.Handle("/api/clusters/{clusterName}/secret-kv-actions/add", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSecretKvAdd)),
	))
	router.Handle("/api/clusters/{clusterName}/secret-kv-actions/edit/{entryName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSecretKvEdit)),
	))
	router.Handle("/api/clusters/{clusterName}/secret-kv-actions/enable/{entryName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSecretKvEnable)),
	))
	router.Handle("/api/clusters/{clusterName}/secret-kv-actions/disable/{entryName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSecretKvDisable)),
	))
	router.Handle("/api/clusters/{clusterName}/secret-kv-actions/remove/{entryName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSecretKvRemove)),
	))
	router.Handle("/api/clusters/{clusterName}/secret-kv-actions/prune-history/{secretKey}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSecretKvPruneHistory)),
	)).Methods(http.MethodPost) // irreversible: never from a GET (a link, a prefetch, a retry)

	// archive list (#2091)
	router.Handle("/api/clusters/{clusterName}/archive-list", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxArchiveList)),
	))
	router.Handle("/api/clusters/{clusterName}/archive-offers", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxArchiveOffers)),
	)).Methods(http.MethodGet)
	router.Handle("/api/clusters/{clusterName}/archive-snapshots/{archiveName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxArchiveSnapshots)),
	))
	router.Handle("/api/clusters/{clusterName}/archive-actions/forget/{archiveName}/{snapshotID}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxArchiveForget)),
	))
	router.Handle("/api/clusters/{clusterName}/archive-actions/snapback/{snapshotID}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxArchiveSnapback)),
	))
	router.Handle("/api/clusters/{clusterName}/archive-actions/snapback-release/{serverName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxArchiveSnapbackRelease)),
	))
	router.Handle("/api/clusters/{clusterName}/archive-actions/add", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxArchiveAdd)),
	))
	router.Handle("/api/clusters/{clusterName}/archive-actions/edit/{archiveName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxArchiveEdit)),
	))
	router.Handle("/api/clusters/{clusterName}/archive-actions/rename/{archiveName}/{newName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxArchiveRename)),
	))
	router.Handle("/api/clusters/{clusterName}/archive-actions/attach/{archiveName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxArchiveAttach)),
	))
	router.Handle("/api/clusters/{clusterName}/archive-actions/detach", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxArchiveAttach)),
	))
	router.Handle("/api/clusters/{clusterName}/archive-actions/remove/{archiveName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxArchiveRemove)),
	))
	router.Handle("/api/clusters/{clusterName}/archive-actions/size/{archiveName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxArchiveSize)),
	))
	router.Handle("/api/clusters/{clusterName}/archive-actions/rebuild-catalogue", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxArchiveRebuildCatalogue)),
	))
	router.Handle("/api/clusters/{clusterName}/archive-actions/rebuild-catalogue/{archiveName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxArchiveRebuildCatalogue)),
	))
	router.Handle("/api/clusters/{clusterName}/archive-actions/drop-missing-snapshots/{archiveName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxArchiveDropMissingSnapshots)),
	))

	router.Handle("/api/clusters/{clusterName}/restic/init", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxResticInitRepo)),
	))

	router.Handle("/api/clusters/{clusterName}/restic/init/{force}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxResticInitRepo)),
	))

	router.Handle("/api/clusters/{clusterName}/restic/task-queue", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxGetResticTaskQueue)),
	))

	router.Handle("/api/clusters/{clusterName}/restic/task-current", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxGetResticCurrentTask)),
	))

	router.Handle("/api/clusters/{clusterName}/restic/task-queue/resume", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxResticTaskQueueResume)),
	))

	router.Handle("/api/clusters/{clusterName}/restic/task-queue/pause", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxResticTaskQueuePause)),
	))

	router.Handle("/api/clusters/{clusterName}/restic/task-queue/cancel/{taskID}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxCancelResticTask)),
	))

	router.Handle("/api/clusters/{clusterName}/restic/task-queue/move/{moveType}/{taskID}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxResticTaskQueueMove)),
	))

	router.Handle("/api/clusters/{clusterName}/restic/task-queue/move/{moveType}/{taskID}/{afterID}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxResticTaskQueueMove)),
	))

	router.Handle("/api/clusters/{clusterName}/restic/task-queue/reset", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxResetResticTaskQueue)),
	))

	router.Handle("/api/clusters/{clusterName}/restic/restore-config", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxResticRestoreConfig)),
	))

	router.Handle("/api/clusters/{clusterName}/restic/restore-config/{force}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxResticRestoreConfig)),
	))

	router.Handle("/api/clusters/{clusterName}/restic/copy", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxResticCopy)),
	))

	router.Handle("/api/clusters/{clusterName}/restic/wipe", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxResticWipeRepo)),
	))

	router.Handle("/api/clusters/{clusterName}/restic/create-bucket", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxResticCreateBucket)),
	)).Methods("POST")

	router.Handle("/api/clusters/{clusterName}/tools", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterTools)),
	))
	router.Handle("/api/clusters/{clusterName}/certificates", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterCertificates)),
	))

	router.Handle("/api/clusters/{clusterName}/queryrules", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterQueryRules)),
	))
	router.Handle("/api/clusters/{clusterName}/top", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterTop)),
	))
	router.Handle("/api/clusters/{clusterName}/shardclusters", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterShardClusters)),
	))
	router.Handle("/api/clusters/{clusterName}/send-vault-token", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterSendVaultToken)),
	))
	router.Handle("/api/clusters/{clusterName}/settings/actions/reload", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSettingsReload)),
	))
	router.Handle("/api/clusters/{clusterName}/settings/actions/accept-compliance", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxAcceptCompliance)),
	)).Methods("POST")
	router.Handle("/api/clusters/{clusterName}/settings/actions/accept-compliance/{type}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxAcceptCompliance)),
	)).Methods("POST")
	router.Handle("/api/clusters/{clusterName}/settings/actions/git-push", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterGitPush)),
	)).Methods("POST")
	router.Handle("/api/clusters/{clusterName}/settings/actions/git-repair", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterGitRepair)),
	)).Methods("POST")
	router.Handle("/api/clusters/{clusterName}/configurator/compliance-diff", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxComplianceDiff)),
	))
	router.Handle("/api/clusters/{clusterName}/settings/actions/reload-plan-info", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxReloadPlanInfo)),
	))
	router.Handle("/api/clusters/settings/actions/switch/{settingName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSwitchGlobalSettings)),
	))
	router.Handle("/api/clusters/settings/actions/switch/{settingName}/{state}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSwitchGlobalSettings)),
	))
	router.Handle("/api/clusters/{clusterName}/settings/actions/switch/{settingName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSwitchSettings)),
	))
	router.Handle("/api/clusters/{clusterName}/settings/actions/switch/{settingName}/{state}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSwitchSettings)),
	))
	router.Handle("/api/clusters/settings/actions/calibrate-iops", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxCalibrateIOPS)),
	)).Methods(http.MethodPost)
	router.Handle("/api/clusters/settings/actions/cloud18-identity", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxCloud18Identity)),
	)).Methods(http.MethodGet)
	// the named orchestrators (ORCHESTRATOR_INTERFACE.md section 3)
	repman.apiOrchestratorsHandler(router)
	// the server credential stores: the server secrets' vault entries (CREDENTIAL_STORES.md "Two levels")
	router.Handle("/api/clusters/settings/actions/server-secret-kv", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerSecretKvList)),
	)).Methods(http.MethodGet)
	for path, h := range map[string]http.HandlerFunc{
		"add":                 repman.handlerMuxServerSecretKvAdd,
		"edit/{entryName}":    repman.handlerMuxServerSecretKvEdit,
		"enable/{entryName}":  repman.handlerMuxServerSecretKvEnable,
		"disable/{entryName}": repman.handlerMuxServerSecretKvDisable,
		"remove/{entryName}":  repman.handlerMuxServerSecretKvRemove,
	} {
		router.Handle("/api/clusters/settings/actions/server-secret-kv/"+path, negroni.New(
			negroni.HandlerFunc(repman.validateTokenMiddleware),
			negroni.Wrap(h),
		)).Methods(http.MethodPost)
	}
	// the admin login by one-time link, for the instance's sysops and extsysops signed in with
	// Cloud18 (ADMIN_LOGIN_REVEAL.md)
	router.Handle("/api/clusters/settings/actions/admin-login-reveal/send", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxAdminLoginRevealSend)),
	)).Methods(http.MethodPost)
	router.Handle("/api/clusters/settings/actions/admin-login-reveal/open", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxAdminLoginRevealOpen)),
	)).Methods(http.MethodPost)
	router.Handle("/api/clusters/settings/actions/license-pull", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxLicensePull)),
	)).Methods(http.MethodPost)
	router.Handle("/api/clusters/settings/actions/calibrate-smt-gain", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxCalibrateSMTGain)),
	)).Methods(http.MethodPost)
	router.Handle("/api/clusters/settings/actions/set/{settingName}/{settingValue:.*}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSetGlobalSettings)),
	))
	router.Handle("/api/clusters/settings/actions/clear/{settingName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSetGlobalSettings)),
	))
	router.Handle("/api/clusters/{clusterName}/settings/actions/set/{settingName}/{settingValue:.*}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSetSettings)),
	))
	router.Handle("/api/clusters/{clusterName}/settings/actions/clear/{settingName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSetSettings)),
	))
	router.Handle("/api/clusters/{clusterName}/settings/actions/change-plan-units/{unit}/{delta}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxChangePlanUnits)),
	))
	router.Handle("/api/clusters/settings/actions/reload-clusters-plans", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxReloadPlans)),
	))
	router.Handle("/api/clusters/settings/actions/reload-clusters-plan-info", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxReloadPlansInfo)),
	))
	router.Handle("/api/clusters/{clusterName}/settings/actions/set-cron/{settingName}/{settingValue:.*}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSetCron)),
	))
	router.Handle("/api/clusters/{clusterName}/settings/actions/add-tag/{type}/{tagValue}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxAddTypeTag)),
	))
	router.Handle("/api/clusters/{clusterName}/settings/actions/drop-tag/{type}/{tagValue}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxDropTypeTag)),
	))
	router.Handle("/api/clusters/{clusterName}/settings/preserved-variables-cnf", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxGetPreservedVarsCnf)),
	))
	router.Handle("/api/clusters/{clusterName}/settings/actions/save-preserved-variables-cnf", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSavePreservedVarsCnf)),
	))
	router.Handle("/api/clusters/{clusterName}/configurator/tags/{tagName}/content", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxGetTagContent)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/reset-failover-control", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterResetFailoverControl)),
	))
	router.Handle("/api/clusters/{clusterName}/test/split-brain-simulator/simulate-arbitrator-failure", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSimulateArbitratorFailure)),
	))
	router.Handle("/api/clusters/{clusterName}/test/split-brain-simulator/simulate-heartbeat-failure", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSimulateHeartbeatFailure)),
	))
	router.Handle("/api/clusters/{clusterName}/test/split-brain-simulator/simulate-master-failure", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSimulateMasterFailure)),
	))
	router.Handle("/api/clusters/{clusterName}/test/split-brain-simulator/simulate-minority", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSimulateMinority)),
	))
	router.Handle("/api/clusters/{clusterName}/test/split-brain-simulator/restore", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSimulateRestore)),
	))
	router.Handle("/api/clusters/{clusterName}/settings/actions/discover", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSetSettingsDiscover)),
	))
	router.Handle("/api/clusters/{clusterName}/settings/actions/apply-dynamic-config", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterApplyDynamicConfig)),
	))
	router.Handle("/api/clusters/{clusterName}/settings/actions/generate-configs/{servertype}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterRegenerateConfigs)),
	))
	router.Handle("/api/clusters/{clusterName}/settings/actions/preserve-variable/{variableName}/{preserve}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterVariablesPreserve)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/add/{clusterShardingName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterShardingAdd)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/switchover", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSwitchover)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/failover", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxFailover)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/certificates-rotate", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxRotateKeys)),
	))
	router.Handle("/api/clusters/{clusterName}/settings/actions/certificates-reload", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterReloadCertificates)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/reset-sla", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxResetSla)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/intervention-start", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxInterventionStart)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/intervention-end", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxInterventionEnd)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/set-active-status", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSetActiveStatus)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/lost-events", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerLostEvents)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/rejoin/{method}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterRejoin)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/unsafe-rejoin/{method}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterRejoin)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/replication/bootstrap/{topology}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxBootstrapReplication)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/replication/cleanup", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxBootstrapReplicationCleanup)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/staging-refresh", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxRefreshStagingCluster)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/staging-reload-script", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxReloadStagingScript)),
	))
	router.Handle("/api/clusters/{clusterName}/services/actions/provision", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServicesProvision)),
	))
	router.Handle("/api/clusters/{clusterName}/services/actions/unprovision", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServicesUnprovision)),
	))
	router.Handle("/api/clusters/{clusterName}/services/actions/start", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServicesStart)),
	)).Methods(http.MethodPost)
	router.Handle("/api/clusters/{clusterName}/services/actions/start", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServicesStartStatus)),
	)).Methods(http.MethodGet)
	router.Handle("/api/clusters/{clusterName}/services/actions/stop", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServicesStop)),
	)).Methods(http.MethodPost)
	router.Handle("/api/clusters/{clusterName}/actions/cancel-rolling-restart", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServicesCancelRollingRestart)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/cancel-rolling-reprov", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServicesCancelRollingReprov)),
	))

	router.Handle("/api/clusters/{clusterName}/actions/stop-traffic", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxStopTraffic)),
	))

	router.Handle("/api/clusters/{clusterName}/actions/start-traffic", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxStartTraffic)),
	))

	router.Handle("/api/clusters/{clusterName}/actions/stop-traffic-staging", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxStopTrafficStaging)),
	))

	router.Handle("/api/clusters/{clusterName}/actions/start-traffic-staging", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxStartTrafficStaging)),
	))

	router.Handle("/api/clusters/{clusterName}/actions/optimize", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterOptimize)),
	))

	router.Handle("/api/clusters/{clusterName}/actions/sysbench", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterSysbench)),
	))

	router.Handle("/api/clusters/{clusterName}/actions/sysbench-stop", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterSysbenchStop)),
	)).Methods("POST")

	router.Handle("/api/clusters/{clusterName}/actions/sysbench-cleanup", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterSysbenchCleanup)),
	)).Methods("POST")

	router.Handle("/api/clusters/{clusterName}/actions/waitdatabases", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterWaitDatabases)),
	))

	router.Handle("/api/clusters/{clusterName}/actions/addserver/{host}/{port}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerAdd)),
	))

	router.Handle("/api/clusters/{clusterName}/actions/addserver/{host}/{port}/{type}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerAdd)),
	))

	router.Handle("/api/clusters/{clusterName}/actions/addserver/{host}/{port}/{type}/{tag:.*}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerAdd)),
	))

	router.Handle("/api/clusters/{clusterName}/actions/dropserver/{serverName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerDropByName)),
	))

	router.Handle("/api/clusters/{clusterName}/actions/dropserver/{host}/{port}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerDrop)),
	))

	router.Handle("/api/clusters/{clusterName}/actions/dropserver/{host}/{port}/{type}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerDrop)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/rolling/upgrade/plan", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxRollingUpgradePlan)),
	)).Methods("GET")
	router.Handle("/api/clusters/{clusterName}/actions/rolling/{action}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxRollingAction)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/rotate-passwords", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerRotatePasswords)),
	))

	router.Handle("/api/clusters/{clusterName}/actions/send-email", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSendEmail)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/send-alert/{hooktype}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSendAlert)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/refresh-apps-template", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxAppRefreshTemplateFromRepo)),
	))

	router.Handle("/api/clusters/{clusterName}/docker/actions/registry-connect", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerDockerRegistryConnect)),
	))
	router.Handle("/api/clusters/{clusterName}/docker/browse/{imageRef:.*}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerDockerImageFilesystemDir)),
	))
	router.Handle("/api/clusters/{clusterName}/schema/{schemaName}/{tableName}/actions/reshard-table", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterSchemaReshardTable)),
	))
	router.Handle("/api/clusters/{clusterName}/schema/{schemaName}/{tableName}/actions/reshard-table/{clusterList}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterSchemaReshardTable)),
	))
	router.Handle("/api/clusters/{clusterName}/schema/{schemaName}/{tableName}/actions/move-table/{clusterShard}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterSchemaMoveTable)),
	))
	router.Handle("/api/clusters/{clusterName}/schema/{schemaName}/{tableName}/actions/universal-table", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterSchemaUniversalTable)),
	))
	router.Handle("/api/clusters/{clusterName}/schema/{schemaName}/{tableName}/actions/checksum-table", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterSchemaChecksumTable)),
	))
	router.Handle("/api/clusters/{clusterName}/schema/{schemaName}/{tableName}/actions/checksum-repair-table", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterSchemaChecksumRepairTable)),
	))
	router.Handle("/api/clusters/{clusterName}/schema/{schemaName}/all/actions/checksum-schema", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterChecksumSchema)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/monitor-schemas", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterMonitorSchemas)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/checksum-all-tables", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterSchemaChecksumAllTable)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/checksum-cancel", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterSchemaChecksumCancel)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/checksum-repair-all-tables", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterSchemaChecksumRepairAllTable)),
	))
	router.Handle("/api/clusters/{clusterName}/schema/{schemaName}/{tableName}/actions/analyze-table/{persistent}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterSchemaAnalyzeTable)),
	))
	router.Handle("/api/clusters/{clusterName}/schema/{schemaName}/all/actions/analyze-schema/{persistent}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterAnalyzeSchema)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/analyze-all-tables/{persistent}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterSchemaAnalyzeAllTables)),
	))

	router.Handle("/api/clusters/{clusterName}/schema", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterSchema)),
	))

	router.Handle("/api/clusters/{clusterName}/schema/events", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterSchemaEvents)),
	)).Methods(http.MethodGet)

	router.Handle("/api/clusters/{clusterName}/graphite-filterlist", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterGraphiteFilterList)),
	))

	router.Handle("/api/clusters/{clusterName}/settings/actions/set-graphite-filterlist/{filterType}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterSetGraphiteFilterList)),
	))

	router.Handle("/api/clusters/{clusterName}/settings/actions/reload-graphite-filterlist", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterReloadGraphiteFilterList)),
	))
	router.Handle("/api/clusters/{clusterName}/settings/actions/reset-graphite-filterlist/{template}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterResetGraphiteFilterList)),
	))
	//PROTECTED ENDPOINTS FOR CLUSTERS TOPOLOGY

	router.Handle("/api/clusters/actions/add/{clusterName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterAdd)),
	))

	router.Handle("/api/clusters/actions/delete/{clusterName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterDelete)),
	))

	router.Handle("/api/clusters/actions/rename/{clusterName}/{newClusterName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterRename)),
	))

	router.Handle("/api/clusters/actions/fetch-dynamic-from-git", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxFetchDynamicClustersFromGit)),
	)).Methods(http.MethodPost)

	router.Handle("/api/clusters/{clusterName}/topology/servers", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServers)),
	))
	router.Handle("/api/clusters/{clusterName}/topology/servers/count", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServersCount)),
	))
	router.Handle("/api/clusters/{clusterName}/topology/master", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxMaster)),
	))
	router.Handle("/api/clusters/{clusterName}/topology/slaves", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSlaves)),
	))
	router.Handle("/api/clusters/{clusterName}/topology/slaves/count", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSlavesCount)),
	))
	router.Handle("/api/clusters/{clusterName}/topology/slaves/index/{slaveIndex}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSlaveIndex)),
	))
	router.Handle("/api/clusters/{clusterName}/topology/slaves/index/{slaveIndex}/attr/{attrName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSlaveAttributeByIndex)),
	))
	router.Handle("/api/clusters/{clusterName}/topology/state/{state}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxGetServersByState)),
	))
	router.Handle("/api/clusters/{clusterName}/topology/state/{state}/count", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxGetServersByStateCount)),
	))
	router.Handle("/api/clusters/{clusterName}/topology/state/{state}/index/{index}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxGetServerByStateAndIndex)),
	))
	router.Handle("/api/clusters/{clusterName}/topology/state/{state}/index/{index}/attr/{attrName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxGetServerAttributeByStateAndIndex)),
	))
	router.Handle("/api/clusters/{clusterName}/topology/logs", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxLog)),
	))
	router.Handle("/api/clusters/{clusterName}/topology/http-logs", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxWebLog)),
	))
	router.Handle("/api/clusters/{clusterName}/topology/http-logs/{logType}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxWebLog)),
	))
	// Alias: cleaner route for typed logs (security, workload, sysbench, etc.)
	router.Handle("/api/clusters/{clusterName}/topology/logs/{logType}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxWebLog)),
	))
	router.Handle("/api/clusters/{clusterName}/topology/proxies", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxProxies)),
	))
	router.Handle("/api/clusters/{clusterName}/topology/apps", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxApps)),
	))
	router.Handle("/api/clusters/{clusterName}/topology/derived-apps", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxDerivedApps)),
	))
	router.Handle("/api/clusters/{clusterName}/users/route-viewers", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxRouteViewers)),
	)).Methods("GET")
	router.Handle("/api/clusters/{clusterName}/topology/alerts", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxAlerts)),
	))
	router.Handle("/api/clusters/{clusterName}/price", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterPrice)),
	))
	router.Handle("/api/clusters/{clusterName}/topology/crashes", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxCrashes)),
	))
	//PROTECTED ENDPOINTS FOR TESTS

	router.Handle("/api/clusters/{clusterName}/tests/actions/run/all", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxTests)),
	))
	router.Handle("/api/clusters/{clusterName}/tests/actions/run/{testName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxOneTest)),
	))

	// endpoint to fetch Cluster.DiffVariables
	router.Handle("/api/clusters/{clusterName}/diffvariables", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerDiffVariables)),
	))

	router.Handle("/api/clusters/{clusterName}/users/add", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxAddClusterUser)),
	))

	router.Handle("/api/clusters/{clusterName}/users/update", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxUpdateClusterUser)),
	))

	router.Handle("/api/clusters/{clusterName}/users/drop", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxDropClusterUser)),
	))

	router.Handle("/api/clusters/{clusterName}/users/rotate-password", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxUserRotatePassword)),
	))

	router.Handle("/api/clusters/{clusterName}/users/send-credentials", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSendCredentials)),
	))
	router.Handle("/api/clusters/{clusterName}/ext-role/subscribe", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSubscribeExternalOps)),
	))
	router.Handle("/api/clusters/{clusterName}/ext-role/quote", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxQuoteExternalOps)),
	))
	router.Handle("/api/clusters/{clusterName}/ext-role/accept", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxAcceptExternalOps)),
	))
	router.Handle("/api/clusters/{clusterName}/ext-role/refuse", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxRefuseExternalOps)),
	))
	router.Handle("/api/clusters/{clusterName}/ext-role/end", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxRemoveExternalOps)),
	))

	router.Handle("/api/clusters/{clusterName}/sales/accept-subscription", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxAcceptSubscription)),
	))

	router.Handle("/api/clusters/{clusterName}/sales/refuse-subscription", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxRejectSubscription)),
	))

	router.Handle("/api/clusters/{clusterName}/sales/end-subscription", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxRemoveSponsor)),
	))

	router.Handle("/api/clusters/{clusterName}/subscribe", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterSubscribe)),
	))

	router.Handle("/api/clusters/{clusterName}/unsubscribe", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxRejectSubscription)),
	))

	router.Handle("/api/clusters/{clusterName}/actions/staging-reseed-from-parent", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxReseedFromParent)),
	))
	router.Handle("/api/clusters/{clusterName}/actions/create-staging", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterCreateStaging)),
	)).Methods(http.MethodPost, http.MethodOptions)
	router.Handle("/api/clusters/{clusterName}/actions/alter-engine", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterAlterEngine)),
	)).Methods(http.MethodPost, http.MethodOptions)
	router.Handle("/api/clusters/{clusterName}/schema/{schemaName}/{tableName}/actions/alter-engine/{engine}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxTableAlterEngine)),
	)).Methods(http.MethodPost, http.MethodOptions)
	router.Handle("/api/clusters/{clusterName}/actions/columnstore-rebalance", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterColumnstoreRebalance)),
	)).Methods(http.MethodPost, http.MethodOptions)
	router.Handle("/api/clusters/{clusterName}/schema/{schemaName}/{tableName}/actions/columnstore-rebalance", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxTableColumnstoreRebalance)),
	)).Methods(http.MethodPost, http.MethodOptions)
	router.Handle("/api/clusters/{clusterName}/actions/create-child", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterCreateChild)),
	)).Methods(http.MethodPost, http.MethodOptions)

	// S3 Provider CRUD routes
	router.Handle("/api/clusters/{clusterName}/s3providers", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterS3ProvidersGet)),
	)).Methods(http.MethodGet)
	router.Handle("/api/clusters/{clusterName}/s3providers/add", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterS3ProviderAdd)),
	)).Methods(http.MethodPost)
	router.Handle("/api/clusters/{clusterName}/s3providers/{name}/modify", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterS3ProviderModify)),
	)).Methods(http.MethodPut)
	router.Handle("/api/clusters/{clusterName}/s3providers/{name}/modify", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterS3ProviderModify)),
	)).Methods(http.MethodPost)
	router.Handle("/api/clusters/{clusterName}/s3providers/{name}/drop", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterS3ProviderDrop)),
	)).Methods(http.MethodDelete)
	router.Handle("/api/clusters/{clusterName}/s3providers/{name}/drop", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterS3ProviderDrop)),
	)).Methods(http.MethodGet)
	router.Handle("/api/clusters/{clusterName}/s3providers/{name}/references", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterS3ProviderReferences)),
	)).Methods(http.MethodGet)
	router.Handle("/api/clusters/{clusterName}/s3providers/{name}/sync/preview", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterS3ProviderSyncPreview)),
	)).Methods(http.MethodPost)
	router.Handle("/api/clusters/{clusterName}/s3providers/{name}/sync/apply", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterS3ProviderSyncApply)),
	)).Methods(http.MethodPost)

	// Register restic-specific routes
	repman.RegisterResticRoutes(router)

	// Security remediation endpoints
	router.Handle("/api/clusters/{clusterName}/security/remediation-plan", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSecurityRemediationPlan)),
	))
	router.Handle("/api/clusters/{clusterName}/security/apply-fix", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSecurityApplyFix)),
	))
	router.Handle("/api/clusters/{clusterName}/security/fix-state/{errKey}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSecurityFixState)),
	))
}

// @Summary Retrieve servers for a specific cluster
// @Description This endpoint retrieves the servers for the specified cluster.
// @Tags ClusterTopology
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {array} map[string]interface{} "List of servers"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Internal Server Error"
// @Router /api/clusters/{clusterName}/topology/servers [get]
func (repman *ReplicationManager) handlerMuxServers(w http.ResponseWriter, r *http.Request) {
	//marshal unmarchal for ofuscation deep copy of struc
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	var err error

	mycluster := repman.getClusterByName(vars["clusterName"])

	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		type ServersContainer struct {
			servers []map[string]interface{}
		}

		res := ServersContainer{
			servers: make([]map[string]interface{}, 0),
		}
		for _, srv := range mycluster.GetServers() {
			if srv == nil {
				continue
			}

			var cont map[string]interface{}
			data, _ := json.Marshal(srv)
			data, err = sjson.SetBytes(data, "binaryLogFiles", srv.BinaryLogFiles.ToNewMap())
			if err != nil {
				http.Error(w, "Encoding error: "+err.Error(), http.StatusInternalServerError)
				return
			}
			// Live restore progress (nil when idle) so the dashboard can render a
			// progress bar / "rejoin reseed in progress, started T" panel per server.
			if rp := srv.GetReseedProgress(); rp != nil {
				data, err = sjson.SetBytes(data, "reseedProgress", rp)
				if err != nil {
					http.Error(w, "Encoding error: "+err.Error(), http.StatusInternalServerError)
					return
				}
			}
			err = json.Unmarshal(data, &cont)
			if err != nil {
				http.Error(w, "Encoding error: "+err.Error(), http.StatusInternalServerError)
				return
			}
			res.servers = append(res.servers, cont)
		}

		e := json.NewEncoder(w)
		e.SetIndent("", "\t")
		err = e.Encode(res.servers)
		if err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API Error encoding JSON: %v", err)
			http.Error(w, "Encoding error", http.StatusInternalServerError)
			return
		}
	} else {

		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// @Summary Return number of servers for that specific named cluster
// @Description Return number of servers for that specific named cluster
// @Tags ClusterTopology
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Number of servers"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Internal Server Error"
// @Router /api/clusters/{clusterName}/topology/servers/count [get]
func (repman *ReplicationManager) handlerMuxServersCount(w http.ResponseWriter, r *http.Request) {
	//marshal unmarchal for ofuscation deep copy of struc
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(strconv.Itoa(len(mycluster.Servers))))
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// @Summary Retrieve all servers by state for a specific cluster
// @Description This endpoint retrieves the servers for the specified cluster.
// @Tags ClusterTopology
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param state path string true "Server State"
// @Success 200 {array} map[string]interface{} "server by state"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Internal Server Error"
// @Router /api/clusters/{clusterName}/topology/state/{state} [get]
func (repman *ReplicationManager) handlerMuxGetServersByState(w http.ResponseWriter, r *http.Request) {
	//marshal unmarchal for ofuscation deep copy of struc
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	var err error

	mycluster := repman.getClusterByName(vars["clusterName"])

	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		type ServersContainer struct {
			servers []map[string]interface{}
		}

		res := ServersContainer{
			servers: make([]map[string]interface{}, 0),
		}
		for _, srv := range mycluster.GetServersByState(vars["state"]) {
			var cont map[string]interface{}
			data, _ := json.Marshal(srv)
			data, err = sjson.SetBytes(data, "binaryLogFiles", srv.BinaryLogFiles.ToNewMap())
			if err != nil {
				http.Error(w, "Encoding error: "+err.Error(), http.StatusInternalServerError)
				return
			}
			err = json.Unmarshal(data, &cont)
			if err != nil {
				http.Error(w, "Encoding error: "+err.Error(), http.StatusInternalServerError)
				return
			}
			res.servers = append(res.servers, cont)
		}

		e := json.NewEncoder(w)
		e.SetIndent("", "\t")
		err = e.Encode(res.servers)
		if err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API Error encoding JSON: %v", err)
			http.Error(w, "Encoding error", http.StatusInternalServerError)
			return
		}
	} else {

		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// @Summary Return number of servers for that specific named cluster
// @Description Return number of servers for that specific named cluster
// @Tags ClusterTopology
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param state path string true "Server State"
// @Success 200 {string} string "Number of servers"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Internal Server Error"
// @Router /api/clusters/{clusterName}/topology/state/{state}/count [get]
func (repman *ReplicationManager) handlerMuxGetServersByStateCount(w http.ResponseWriter, r *http.Request) {
	//marshal unmarchal for ofuscation deep copy of struc
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		counter := 0
		for _, srv := range mycluster.Servers {
			if srv.State == vars["state"] {
				counter++
			}
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(strconv.Itoa(counter)))
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// @Summary Retrieve server by state and index for a specific cluster
// @Description This endpoint retrieves the server for the specified cluster.
// @Tags ClusterTopology
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param state path string true "Server State"
// @Param index path string true "Index"
// @Success 200 {object} map[string]interface{} "server by state"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Internal Server Error"
// @Router /api/clusters/{clusterName}/topology/state/{state}/index/{index} [get]
func (repman *ReplicationManager) handlerMuxGetServerByStateAndIndex(w http.ResponseWriter, r *http.Request) {
	//marshal unmarchal for ofuscation deep copy of struc
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)

	mycluster := repman.getClusterByName(vars["clusterName"])

	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		index, err := strconv.Atoi(vars["index"])
		if err != nil {
			http.Error(w, "Invalid index", http.StatusInternalServerError)
			return
		}

		srv, err := mycluster.GetServerByStateAndIndex(vars["state"], index)
		if srv == nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		data, _ := json.Marshal(srv)
		data, err = sjson.SetBytes(data, "binaryLogFiles", srv.BinaryLogFiles.ToNewMap())
		if err != nil {
			http.Error(w, "Encoding error: "+err.Error(), http.StatusInternalServerError)
			return
		}

		w.WriteHeader(http.StatusOK)
		w.Write(data)
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// @Summary Retrieve server attributes by state and index for a specific cluster
// @Description This endpoint retrieves the servers for the specified cluster.
// @Tags ClusterTopology
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param state path string true "Server State"
// @Param index path string true "Index"
// @Param attrName path string true "Attribute Name with dot notation"
// @Success 200 {object} map[string]interface{} "Server (partial based on attrName)"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Internal Server Error"
// @Router /api/clusters/{clusterName}/topology/state/{state}/index/{index}/attr/{attrName} [get]
func (repman *ReplicationManager) handlerMuxGetServerAttributeByStateAndIndex(w http.ResponseWriter, r *http.Request) {
	//marshal unmarchal for ofuscation deep copy of struc
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)

	mycluster := repman.getClusterByName(vars["clusterName"])

	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		index, err := strconv.Atoi(vars["index"])
		if err != nil {
			http.Error(w, "Invalid index", http.StatusInternalServerError)
			return
		}

		srv, err := mycluster.GetServerByStateAndIndex(vars["state"], index)
		if srv == nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		re := regexp.MustCompile(`\.\[(\d+)\]`)
		var value []byte
		var resultval gjson.Result
		var jsonpath = re.ReplaceAllString(vars["attrName"], `.$1`) // replace .[n] with .n for gjson compatibility

		if vars["attrName"] == "binaryLogFiles" {
			value, _ = json.Marshal(srv.BinaryLogFiles.ToNewMap())
		} else {
			if strings.HasPrefix(vars["attrName"], "binaryLogFiles.") {
				data, _ := json.Marshal(srv.BinaryLogFiles.ToNewMap())
				resultval = gjson.GetBytes(data, strings.TrimPrefix(jsonpath, "binaryLogFiles."))
			} else {
				data, _ := json.Marshal(srv)
				resultval = gjson.GetBytes(data, jsonpath)
			}

			if !resultval.Exists() {
				http.Error(w, "Attribute not found", http.StatusInternalServerError)
				return
			}

			value = []byte(resultval.String())
		}

		w.WriteHeader(http.StatusOK)
		w.Write(value)
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// @Summary Shows the slaves for that specific named cluster
// @Description Shows the slaves for that specific named cluster
// @Tags ClusterTopology
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {array} map[string]interface{} "A list of slaves"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Internal Server Error"
// @Router /api/clusters/{clusterName}/topology/slaves [get]
func (repman *ReplicationManager) handlerMuxSlaves(w http.ResponseWriter, r *http.Request) {
	//marshal unmarchal for ofuscation deep copy of struc
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		data, _ := json.Marshal(mycluster.GetSlaves())
		var srvs []*cluster.ServerMonitor

		err := json.Unmarshal(data, &srvs)
		if err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API Error decoding JSON: %v", err)
			http.Error(w, "Encoding error", http.StatusInternalServerError)
			return
		}
		for i := range srvs {
			srvs[i].Pass = "XXXXXXXX"
		}
		e := json.NewEncoder(w)
		e.SetIndent("", "\t")
		err = e.Encode(srvs)
		if err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API Error encoding JSON: %v", err)
			http.Error(w, "Encoding error", http.StatusInternalServerError)
			return
		}
	} else {

		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// @Summary Return number of slaves for that specific named cluster
// @Description Return number of slaves for that specific named cluster
// @Tags ClusterTopology
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Number of slaves"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Internal Server Error"
// @Router /api/clusters/{clusterName}/topology/slaves/count [get]
func (repman *ReplicationManager) handlerMuxSlavesCount(w http.ResponseWriter, r *http.Request) {
	//marshal unmarchal for ofuscation deep copy of struc
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(strconv.Itoa(len(mycluster.GetSlaves()))))
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// @Summary Shows the slaves for that specific named cluster
// @Description Shows the slaves for that specific named cluster
// @Tags ClusterTopology
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param slaveIndex path string true "Slave Index (start from 0)"
// @Success 200 {object} map[string]interface{} "Slave Data"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Internal Server Error"
// @Router /api/clusters/{clusterName}/topology/slaves/index/{slaveIndex} [get]
func (repman *ReplicationManager) handlerMuxSlaveIndex(w http.ResponseWriter, r *http.Request) {
	// Marshal/unmarshal for obfuscation deep copy of struct
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Content-Type", "application/json")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "Cluster not found", http.StatusNotFound)
		return
	}

	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}

	index, err := strconv.Atoi(vars["slaveIndex"])
	if err != nil {
		http.Error(w, "Invalid slave index", http.StatusBadRequest)
		return
	}

	slave := mycluster.GetSlaveByIndex(index)
	if slave == nil {
		http.Error(w, "Slave not found", http.StatusNotFound)
		return
	}

	data, err := json.Marshal(slave)
	if err != nil {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API Error marshaling slave: %v", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	var srv cluster.ServerMonitor
	err = json.Unmarshal(data, &srv)
	if err != nil {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API Error unmarshaling slave: %v", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	srv.Pass = "XXXXXXXX"
	e := json.NewEncoder(w)
	e.SetIndent("", "\t")
	err = e.Encode(&srv)
	if err != nil {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API Error encoding JSON: %v", err)
		// Cannot send http.Error here as headers are already sent
		return
	}
}

// @Summary Shows the slaves for that specific named cluster
// @Description Shows the slaves for that specific named cluster
// @Tags ClusterTopology
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param slaveIndex path string true "Slave Index (start from 0)"
// @Param attrName path string true "Attribute Name (using json path notation split by dot)"
// @Success 200 {object} map[string]interface{} "Slave Attribute (partial based on attrName)"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Internal Server Error"
// @Router /api/clusters/{clusterName}/topology/slaves/index/{slaveIndex}/attr/{attrName} [get]
func (repman *ReplicationManager) handlerMuxSlaveAttributeByIndex(w http.ResponseWriter, r *http.Request) {
	//marshal unmarchal for ofuscation deep copy of struc
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		index, err := strconv.Atoi(vars["slaveIndex"])
		if err != nil {
			http.Error(w, "Invalid index", http.StatusInternalServerError)
			return
		}

		slave := mycluster.GetSlaveByIndex(index)
		if slave == nil {
			http.Error(w, "Slave not found", http.StatusInternalServerError)
			return
		}

		re := regexp.MustCompile(`\.\[(\d+)\]`)
		var value []byte
		var resultval gjson.Result
		var jsonpath = re.ReplaceAllString(vars["attrName"], `.$1`) // replace .[n] with .n for gjson compatibility
		// get the value from the json path
		// if the attribute is binaryLogFiles, we need to convert the map to json
		// if the attribute is binaryLogFiles.*, we need to convert the map to json and get the value from the json path
		// otherwise, we just get the value from the json path
		if vars["attrName"] == "binaryLogFiles" {
			value, _ = json.Marshal(slave.BinaryLogFiles.ToNewMap())
		} else {
			if strings.HasPrefix(vars["attrName"], "binaryLogFiles.") {
				data, _ := json.Marshal(slave.BinaryLogFiles.ToNewMap())
				resultval = gjson.GetBytes(data, strings.TrimPrefix(jsonpath, "binaryLogFiles."))
			} else {
				data, _ := json.Marshal(slave)
				resultval = gjson.GetBytes(data, jsonpath)
			}

			// if the value is not found, return an error
			if !resultval.Exists() {
				http.Error(w, "Attribute not found", http.StatusInternalServerError)
				return
			}

			// convert the value to bytes
			value = []byte(resultval.String())
		}

		// Write the value to the response
		w.WriteHeader(http.StatusOK)
		w.Write(value)
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// @Summary Shows the proxies for that specific named cluster
// @Description Shows the proxies for that specific named cluster
// @Tags ClusterTopology
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {array} map[string]interface{} "A list of proxies"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Internal Server Error"
// @Router /api/clusters/{clusterName}/topology/proxies [get]
func (repman *ReplicationManager) handlerMuxProxies(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	//marshal unmarchal for ofuscation deep copy of struc
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		data, _ := json.Marshal(mycluster.GetProxies())
		var prxs []*cluster.Proxy
		err := json.Unmarshal(data, &prxs)
		if err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API Error encoding JSON: %v", err)
			http.Error(w, "Encoding error", http.StatusInternalServerError)
			return
		}
		for _, p := range prxs {
			if p != nil {
				p.Graphs = p.GraphsOf() // what the Graphs page draws of it
			}
		}
		e := json.NewEncoder(w)
		e.SetIndent("", "\t")
		err = e.Encode(prxs)
		if err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API Error encoding JSON: %v", err)
			http.Error(w, "Encoding error", http.StatusInternalServerError)
			return
		}
	} else {

		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// @Summary Shows the alerts for that specific named cluster
// @Description Shows the alerts for that specific named cluster
// @Tags ClusterTopology
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {object} cluster.Alerts "A list of alerts"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Internal Server Error"
// @Router /api/clusters/{clusterName}/topology/alerts [get]
func (repman *ReplicationManager) handlerMuxAlerts(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	a := new(cluster.Alerts)
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		a.Errors = mycluster.GetStateMachine().GetOpenErrors()
		a.Warnings = mycluster.GetStateMachine().GetOpenWarnings()
		a.Infos = mycluster.GetStateMachine().GetOpenInfos()
		e := json.NewEncoder(w)
		e.SetIndent("", "\t")
		err := e.Encode(a)
		if err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API Error encoding JSON: %v", err)
			http.Error(w, "Encoding error", http.StatusInternalServerError)
			return
		}
	} else {

		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// @Summary Rotate keys for a specific cluster
// @Description Rotate the keys for the specified cluster
// @Tags ClusterCertificates
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Keys rotated successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/certificates-rotate [post]
func (repman *ReplicationManager) handlerMuxRotateKeys(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		mycluster.KeyRotation()
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// @Summary Reset SLA for a specific cluster
// @Description Reset the SLA for the specified cluster
// @Tags ClusterActions
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "SLA reset successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/reset-sla [post]
func (repman *ReplicationManager) handlerMuxResetSla(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		mycluster.SetEmptySla()
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxFailover handles the failover process for a given cluster.
// @Summary Handles the failover process for a given cluster.
// @Description This endpoint triggers a master failover for the specified cluster.
// @Tags ClusterActions
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Successfully triggered failover"
// @Failure 403 {string} string "No valid ACL"
// @Failure 409 {string} string "Master is still up; use switchover for a planned role change"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/failover [post]
func (repman *ReplicationManager) handlerMuxFailover(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		if err := mycluster.Failover(); err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, cluster.ErrFailoverMasterHealthy) {
				status = http.StatusConflict
			}
			http.Error(w, err.Error(), status)
			return
		}
	} else {

		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxClusterShardingAdd handles the addition of a sharding cluster to an existing cluster.
// @Summary Add a sharding cluster to an existing cluster
// @Description This endpoint adds a sharding cluster to an existing cluster and triggers a rolling restart.
// @Tags ClusterTopology
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param clusterShardingName path string true "Cluster Sharding Name"
// @Success 200 {string} string "Sharding cluster added successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/add/{clusterShardingName} [post]
func (repman *ReplicationManager) handlerMuxClusterShardingAdd(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		repman.AddCluster(vars["clusterShardingName"], vars["clusterName"])
		mycluster.RollingRestart()
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxRollingAction dispatches rolling cluster actions based on the {action} path parameter.
// @Summary Trigger a rolling action on a cluster
// @Description Triggers one of: restart, reprov, upgrade, jobs-upgrade.
// @Description reprov and upgrade are long-running and return 202 Accepted immediately; the operation runs in the background.
// @Tags ClusterMaintenance
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param action path string true "Rolling action" Enums(restart,reprov,upgrade,jobs-upgrade)
// @Param target query string false "upgrade only: the release to move to, a method of the image list: patch (default: the declared prov-db-image resolved by the list), next-minor, next-lts, next-major, last-lts, previous-minor, previous-major (downgrades), version" Enums(patch,next-minor,next-lts,next-major,last-lts,previous-minor,previous-major,version)
// @Param version query string false "upgrade with target=version: the release or line to move to"
// @Success 200 {string} string "Action triggered successfully"
// @Success 202 {string} string "Long-running action started in background (reprov, upgrade)"
// @Failure 400 {string} string "Unknown rolling action"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/rolling/{action} [post]
func (repman *ReplicationManager) handlerMuxRollingAction(w http.ResponseWriter, r *http.Request) {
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
	switch vars["action"] {
	case "restart":
		go func() { mycluster.RollingRestart() }()
		w.WriteHeader(http.StatusAccepted)
		w.Write([]byte("Rolling restart started"))
	case "reprov":
		go func() { mycluster.RollingReprov() }()
		w.WriteHeader(http.StatusAccepted)
		w.Write([]byte("Rolling reprov started"))
	case "upgrade":
		// The target is a method of the image list (#1862): declare, pin the service
		// definitions on the release, push them, then the rolling part in background.
		target := r.URL.Query().Get("target")
		if target == "" {
			target = releases.TargetPatch
		}
		plan, err := mycluster.PrepareRollingUpgrade(target, r.URL.Query().Get("version"))
		if err != nil {
			http.Error(w, "Rolling upgrade refused: "+err.Error(), http.StatusBadRequest)
			return
		}
		go func() { mycluster.RunRollingUpgrade(plan) }()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		plan.Status = "rolling " + plan.Mechanic + " started"
		json.NewEncoder(w).Encode(plan)
	case "jobs-upgrade":
		mycluster.SetRollingJobsUpgradeState()
		w.Write([]byte("Cluster flagged for jobs upgrade"))
	default:
		http.Error(w, "Unknown rolling action: "+vars["action"], http.StatusBadRequest)
	}
}

// handlerMuxRollingUpgradePlan answers what a rolling upgrade to a target would do,
// from the image list, without touching the cluster.
// @Summary Plan a rolling upgrade
// @Description Resolves the target with the image list of the configurator (patch, next-minor, next-lts, next-major, last-lts, version) from the line the nodes run and describes the steps, the target release, what prov-db-image declares afterwards and the warnings. Nothing is changed.
// @Tags ClusterMaintenance
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param target query string false "patch (default), next-minor, next-lts, next-major, last-lts, previous-minor, previous-major, version" Enums(patch,next-minor,next-lts,next-major,last-lts,previous-minor,previous-major,version)
// @Param version query string false "with target=version: the release or line to move to"
// @Success 200 {object} cluster.RollingUpgradePlan
// @Failure 400 {string} string "Target not resolvable"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/rolling/upgrade/plan [get]
func (repman *ReplicationManager) handlerMuxRollingUpgradePlan(w http.ResponseWriter, r *http.Request) {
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
	target := r.URL.Query().Get("target")
	if target == "" {
		target = releases.TargetPatch
	}
	plan, err := mycluster.PlanRollingUpgrade(target, r.URL.Query().Get("version"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(plan)
}

// handlerMuxStartTraffic handles the start traffic process for a given cluster.
// @Summary Start traffic for a specific cluster
// @Description This endpoint starts traffic for the specified cluster.
// @Tags ClusterTraffics
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Successfully started traffic"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/start-traffic [post]
func (repman *ReplicationManager) handlerMuxStartTraffic(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		mycluster.SetTraffic(true)
	} else {

		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxStopTraffic handles the stop traffic process for a given cluster.
// @Summary Stop traffic for a specific cluster
// @Description This endpoint stops traffic for the specified cluster.
// @Tags ClusterTraffics
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Successfully stopped traffic"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/stop-traffic [post]
func (repman *ReplicationManager) handlerMuxStopTraffic(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		mycluster.SetTraffic(false)
	} else {

		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxStartTraffic handles the start traffic process for a given cluster.
// @Summary Start traffic for a specific cluster
// @Description This endpoint starts traffic for the specified cluster.
// @Tags ClusterTraffics
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Successfully started traffic"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/start-traffic-staging [post]
func (repman *ReplicationManager) handlerMuxStartTrafficStaging(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		mycluster.SetTrafficStaging(true)
	} else {

		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxStopTraffic handles the stop traffic process for a given cluster.
// @Summary Stop traffic for a specific cluster
// @Description This endpoint stops traffic for the specified cluster.
// @Tags ClusterTraffics
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Successfully stopped traffic"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/stop-traffic-staging [post]
func (repman *ReplicationManager) handlerMuxStopTrafficStaging(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		mycluster.SetTrafficStaging(false)
	} else {

		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxBootstrapReplicationCleanup handles the cleanup process for replication bootstrap.
// @Summary Cleanup replication bootstrap for a specific cluster
// @Description This endpoint triggers the cleanup process for replication bootstrap for the specified cluster.
// @Tags ClusterReplication
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Successfully cleaned up replication bootstrap"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/replication/cleanup [post]
func (repman *ReplicationManager) handlerMuxBootstrapReplicationCleanup(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)

	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {

		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		err := mycluster.BootstrapReplicationCleanup(false)
		if err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API Error Cleanup Replication: %s", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
	}
}

// handlerMuxBootstrapReplication handles the bootstrap replication process for a given cluster.
// @Summary Bootstrap replication for a specific cluster
// @Description This endpoint triggers the bootstrap replication process for the specified cluster.
// @Tags ClusterReplication
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param topology path string true "Topology"
// @Success 200 {string} string "Successfully bootstrapped replication"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/replication/bootstrap/{topology} [post]
func (repman *ReplicationManager) handlerMuxBootstrapReplication(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		if err := mycluster.BootstrapTopology(vars["topology"]); err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Error bootstraping topology %s", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		if err := mycluster.BootstrapReplication(true, false); err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Error bootstraping replication %s", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
	}
}

// handlerMuxServicesProvision handles the provisioning of services for a given cluster.
// @Summary Provision services for a specific cluster
// @Description This endpoint provisions services for the specified cluster.
// @Tags ClusterProvision
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Successfully provisioned services"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/services/actions/provision [post]
func (repman *ReplicationManager) handlerMuxServicesProvision(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		err := mycluster.Bootstrap()
		if err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API Error Bootstrap Micro Services + replication: %s", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
	}
}

// handlerMuxServicesUnprovision handles the unprovisioning of services for a given cluster.
// @Summary Unprovision services for a specific cluster
// @Description This endpoint unprovisions services for the specified cluster.
// @Tags ClusterProvision
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Successfully unprovisioned services"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/services/actions/unprovision [post]
func (repman *ReplicationManager) handlerMuxServicesUnprovision(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		mycluster.Unprovision()
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
	}
}

// handlerMuxServicesCancelRollingRestart handles the cancellation of rolling restart for a given cluster.
// @Summary Cancel rolling restart for a specific cluster
// @Description This endpoint cancels the rolling restart for the specified cluster.
// @Tags ClusterMaintenance
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Successfully cancelled rolling restart"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/cancel-rolling-restart [post]
func (repman *ReplicationManager) handlerMuxServicesCancelRollingRestart(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		mycluster.CancelRollingRestart()
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
	}
}

// handlerMuxServicesCancelRollingReprov handles the cancellation of rolling reprovision for a given cluster.
// @Summary Cancel rolling reprovision for a specific cluster
// @Description This endpoint cancels the rolling reprovision for the specified cluster.
// @Tags ClusterProvision
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Successfully cancelled rolling reprovision"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/cancel-rolling-reprov [post]
func (repman *ReplicationManager) handlerMuxServicesCancelRollingReprov(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		mycluster.CancelRollingReprov()
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
	}
}

// handlerMuxSetSettingsDiscover handles the discovery of settings for a given cluster.
// @Summary Discover settings for a specific cluster
// @Description This endpoint triggers the discovery of settings for the specified cluster.
// @Tags ClusterSettings
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Successfully discovered settings"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/settings/actions/discover [post]
func (repman *ReplicationManager) handlerMuxSetSettingsDiscover(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		err := mycluster.ConfigDiscovery()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
	}
}

// handlerMuxClusterResetFailoverControl handles the reset of failover control for a given cluster.
// @Summary Reset failover control for a specific cluster
// @Description This endpoint resets the failover control for the specified cluster.
// @Tags ClusterActions
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Successfully reset failover control"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/reset-failover-control [post]
func (repman *ReplicationManager) handlerMuxClusterResetFailoverControl(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		mycluster.ResetFailoverCtr()
	} else {

		http.Error(w, "No cluster", http.StatusInternalServerError)
	}
}

// splitBrainSimGuard resolves the cluster, validates the ACL and the
// cluster-test grant, and parses ?duration=<seconds> (default 120). It is the
// common preamble to every split-brain-simulator endpoint. Returns the cluster
// and duration; on any failure it writes the HTTP error and returns ok=false.
func (repman *ReplicationManager) splitBrainSimGuard(w http.ResponseWriter, r *http.Request) (mycluster *cluster.Cluster, secs int, ok bool) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster = repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return nil, 0, false
	}
	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return nil, 0, false
	}
	if u, ok := repman.requestACLUser(r, mycluster); !ok || !u.Grants[config.GrantClusterTest] {
		http.Error(w, "No cluster-test grant", http.StatusForbidden)
		return nil, 0, false
	}
	secs = 120
	if d := r.URL.Query().Get("duration"); d != "" {
		v, err := strconv.Atoi(d)
		if err != nil || v <= 0 {
			http.Error(w, "Invalid duration", http.StatusBadRequest)
			return nil, 0, false
		}
		secs = v
	}
	return mycluster, secs, true
}

// handlerMuxSimulateArbitratorFailure cuts THIS repman's link to the arbitrator
// (DC3): it stops reporting and bails out of the election so its arbitrator row
// expires, exactly as if the DC3 link were physically severed. Per-cluster,
// bounded by ?duration=<seconds>, auto-restores. Requires the cluster-test grant.
func (repman *ReplicationManager) handlerMuxSimulateArbitratorFailure(w http.ResponseWriter, r *http.Request) {
	mycluster, secs, ok := repman.splitBrainSimGuard(w, r)
	if !ok {
		return
	}
	mycluster.SimulateArbitratorFailure(time.Duration(secs) * time.Second)
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"simulate":"arbitrator-failure","cluster":"%s","duration":%d}`, mycluster.Name, secs)
}

// handlerMuxSimulateHeartbeatFailure darkens THIS node's inbound /api/heartbeat
// handler: the peer's outbound heartbeat request times out against a sleeping
// handler, producing a real peer-unreachable detection (GWARN006). Server-level
// and one-directional by design — each node darkens only itself, so cutting one
// side never magically affects the other direction. Bounded, auto-restores.
func (repman *ReplicationManager) handlerMuxSimulateHeartbeatFailure(w http.ResponseWriter, r *http.Request) {
	mycluster, secs, ok := repman.splitBrainSimGuard(w, r)
	if !ok {
		return
	}
	repman.SimulateHeartbeatFailure(int64(secs))
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"simulate":"heartbeat-failure","cluster":"%s","duration":%d}`, mycluster.Name, secs)
}

// handlerMuxSimulateMasterFailure cuts THIS repman's DB link to the master only,
// leaving the slaves reachable so the majority side can still promote. Per-server,
// used when the master is colocated on the isolated (minority) side. Bounded by
// ?duration=<seconds>, auto-restores. Requires the cluster-test grant.
func (repman *ReplicationManager) handlerMuxSimulateMasterFailure(w http.ResponseWriter, r *http.Request) {
	mycluster, secs, ok := repman.splitBrainSimGuard(w, r)
	if !ok {
		return
	}
	mycluster.SimulateMasterFailure(time.Duration(secs) * time.Second)
	// Clear the failover counters on THIS repman (the one whose master access we just
	// cut = the side that will fail over) at test start, so a prior test cycle's
	// FailoverCtr/FailoverTs cannot veto this failover (MaxClusterFailoverCount /
	// between-failover-time). Same effect as POST .../actions/reset-failover-control.
	mycluster.ResetFailoverCtr()
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"simulate":"master-failure","cluster":"%s","duration":%d}`, mycluster.Name, secs)
}

// handlerMuxSimulateMinority marks THIS repman the minority side of the partition —
// instance-wide, on every cluster it drives, like a real DC isolation. While armed
// the arbitrator link reads as severed, so this side cannot confirm authority and
// must step down through the real fail-safe path (master read-only, Active->Standby
// yield, peers Suspect). Aimed at the ACTIVE instance: standby is the OUTCOME the
// test observes, never an input. Bounded by ?duration=<seconds>, auto-restores.
// Requires the cluster-test grant.
func (repman *ReplicationManager) handlerMuxSimulateMinority(w http.ResponseWriter, r *http.Request) {
	mycluster, secs, ok := repman.splitBrainSimGuard(w, r)
	if !ok {
		return
	}
	mycluster.SimulateMinority(time.Duration(secs) * time.Second)
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"simulate":"minority","cluster":"%s","duration":%d}`, mycluster.Name, secs)
}

// handlerMuxSimulateRestore clears every simulated cut on this instance: the
// per-cluster arbitrator/database/master cuts and the server-level heartbeat.
func (repman *ReplicationManager) handlerMuxSimulateRestore(w http.ResponseWriter, r *http.Request) {
	mycluster, _, ok := repman.splitBrainSimGuard(w, r)
	if !ok {
		return
	}
	mycluster.RestoreSplitBrainSimulation()
	repman.RestoreHeartbeat()
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"simulate":"restored","cluster":"%s"}`, mycluster.Name)
}

// handlerMuxSwitchover handles the switchover process for a given cluster.
// @Summary Handles the switchover process for a given cluster.
// @Description This endpoint triggers a master switchover for the specified cluster.
// @Tags ClusterActions
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param prefmaster formData string false "Preferred Master"
// @Success 200 {string} string "Successfully triggered switchover"
// @Failure 400 {string} string "Master failed or preferred master not found"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/switchover [post]
func (repman *ReplicationManager) handlerMuxSwitchover(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "REST API received switchover request")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		r.ParseForm() // Parses the request body
		newPrefMaster := r.Form.Get("prefmaster")
		if err := mycluster.Switchover(newPrefMaster, false); err != nil {
			switch {
			case errors.Is(err, cluster.ErrPreferredMasterNotFound):
				mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Switchover rejected: %s", err)
				http.Error(w, err.Error(), http.StatusBadRequest)
			case errors.Is(err, cluster.ErrSwitchoverMasterFailed):
				mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Master failed, cannot initiate switchover")
				http.Error(w, "Master failed", http.StatusBadRequest)
			default:
				mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Switchover request failed: %s", err)
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
			return
		}

	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
	}
}

// handlerMuxMaster handles the HTTP request to retrieve the master of a specified cluster.
// @Summary Retrieve master of a cluster
// @Description This endpoint retrieves the master of a specified cluster and returns it in JSON format.
// @Tags ClusterTopology
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {object} map[string]interface{} "Master server"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Internal Server Error"
// @Router /api/clusters/{clusterName}/topology/master [get]
func (repman *ReplicationManager) handlerMuxMaster(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		m := mycluster.GetMaster()
		var srvs *cluster.ServerMonitor
		if m != nil {
			data, _ := json.Marshal(m)

			err := json.Unmarshal(data, &srvs)
			if err != nil {
				mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API Error decoding JSON: %v", err)
				http.Error(w, "Encoding error", http.StatusInternalServerError)
				return
			}
			srvs.Pass = "XXXXXXXX"
		}
		e := json.NewEncoder(w)
		e.SetIndent("", "\t")
		err := e.Encode(srvs)
		if err != nil {
			http.Error(w, "Encoding error", http.StatusInternalServerError)
			return
		}
	} else {

		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxClusterTools returns the local tools replication-manager found for a cluster.
// @Summary Local tools and their versions
// @Description The command line tools found on this replication-manager for the cluster (database client, dump and binlog clients, mydumper, sysbench, restic) with their detected version; a tool that was not found is absent.
// @Tags Cluster
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {object} map[string]string "tool name to version"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Internal Server Error"
// @Router /api/clusters/{clusterName}/tools [get]
func (repman *ReplicationManager) handlerMuxClusterTools(w http.ResponseWriter, r *http.Request) {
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
	e := json.NewEncoder(w)
	e.SetIndent("", "\t")
	if err := e.Encode(mycluster.GetToolsVersions()); err != nil {
		http.Error(w, "Encoding error", http.StatusInternalServerError)
	}
}

// handlerMuxClusterCertificates handles the retrieval of client certificates for a given cluster.
// @Summary Retrieve client certificates for a specific cluster
// @Description This endpoint retrieves the client certificates for the specified cluster.
// @Tags ClusterCertificates
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {array} map[string]interface{} "List of client certificates"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Internal Server Error"
// @Router /api/clusters/{clusterName}/certificates [get]
func (repman *ReplicationManager) handlerMuxClusterCertificates(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		e := json.NewEncoder(w)
		e.SetIndent("", "\t")
		certs, err := mycluster.GetClientCertificates()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		err = e.Encode(certs)
		if err != nil {
			http.Error(w, "Encoding error", http.StatusInternalServerError)
			return
		}
	} else {

		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxClusterTags handles the retrieval of tags for a given cluster.
// @Summary Retrieve tags for a specific cluster
// @Description This endpoint retrieves the tags for the specified cluster.
// @Tags ClusterTags
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {array} string "List of tags"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Internal Server Error"
// @Router /api/clusters/{clusterName}/tags [get]
func (repman *ReplicationManager) handlerMuxClusterTags(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		e := json.NewEncoder(w)
		e.SetIndent("", "\t")
		err := e.Encode(mycluster.Configurator.Catalogue(configurator.TypeDB))
		if err != nil {
			http.Error(w, "Encoding error", http.StatusInternalServerError)
			return
		}
	} else {

		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxClusterBackups handles the retrieval of backups for a given cluster.
// @Summary Retrieve backups for a specific cluster
// @Description This endpoint retrieves the backups for the specified cluster, by id: each backup's record, with what the restore selection reads of it: capabilities (compress, encrypt, parallel, can-partial-restorable, gtid), location (local: replication-manager's own disk; remote: the bucket through the backups folder mount; archive: only in a snapshot of the attached archive), archived (the attached archive holds a snapshot of it), proven (a test restore of its file, still unchanged) and restoreCandidate (a restore or reseed picks among it now: its server's last logical or physical backup).
// @Description Required grant: cluster-show-backups
// @Tags ClusterBackups
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {object} map[int64]cluster.BackupView "Backups by id"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/backups [get]
func (repman *ReplicationManager) handlerMuxClusterBackups(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		e := json.NewEncoder(w)
		e.SetIndent("", "\t")
		// each backup with what the restore selection reads of it (capabilities, location,
		// proven, restore candidate), the record's fields unchanged
		err := e.Encode(mycluster.GetBackupsView())
		if err != nil {
			http.Error(w, "Encoding error", http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

type resticSnapshotResponse struct {
	backupmgr.BackupSnapshot
	Metadata       []*cluster.SnapshotMetadataSummary `json:"metadata,omitempty"`
	MetadataReady  bool                               `json:"metadataReady"`
	MetadataStatus string                             `json:"metadataStatus"`
	MetadataError  string                             `json:"metadataError,omitempty"`
}

type resticSnapshotsResponse struct {
	RepoPath  string                   `json:"repo_path,omitempty"`
	Stats     backupmgr.BackupStat     `json:"stats"`
	Snapshots []resticSnapshotResponse `json:"snapshots"`
}

// handlerMuxClusterBackupStat handles the retrieval of backup stats for a given cluster.
// @Summary Retrieve backup stats for a specific cluster
// @Description This endpoint retrieves the backup stats for the specified cluster.
// @Description Required grant: cluster-show-backups
// @Tags ClusterBackups
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {array} backupmgr.BackupStat "List of backups"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/backups/stats [get]
func (repman *ReplicationManager) handlerMuxClusterBackupStat(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		e := json.NewEncoder(w)
		e.SetIndent("", "\t")
		err := e.Encode(mycluster.GetBackupStat())
		if err != nil {
			http.Error(w, "Encoding error", http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxClusterBackupReconcile handles the manual reconciliation of backup metadata with restic snapshots.
// @Summary Reconcile backup metadata with restic snapshots
// @Description This endpoint triggers a manual reconciliation check to detect drift between backup metadata files and restic snapshots.
// @Description Required grant: db-backup
// @Tags ClusterBackup
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {object} cluster.ReconciliationReport "Reconciliation report with orphaned and missing metadata"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "Cluster not found"
// @Failure 500 {string} string "Reconciliation failed"
// @Router /api/clusters/{clusterName}/backups/reconcile [post]
func (repman *ReplicationManager) handlerMuxClusterBackupReconcile(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "Cluster not found", http.StatusNotFound)
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}

	report, err := mycluster.ReconcileSnapshotMetadata()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	e := json.NewEncoder(w)
	e.SetIndent("", "\t")
	err = e.Encode(report)
	if err != nil {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API encoding error %s", err)
	}
}

// handlerMuxClusterBackupVerifyDefault starts verification at backup-verification-level.
// @Summary Verify a backup by ID
// @Description Starts the verification of a logical backup in the background: integrity reads it as a restore would, restore also loads it into backup-verification-host. Without a level, backup-verification-level applies. A mysqldump backup whose file is on disk is verified from the file; the result is in the backup's verification field. A mysqldump or mydumper backup kept only in its restic archive is verified from the copy fetched from its snapshot into a staging directory (the integrity level reads it, the restore level loads it into backup-verification-host; for mydumper that load is made in-process by replication-manager, not by myloader, and its notes say what it does not do); the result is in the backup's archiveVerification field, with the archive, the snapshot, the artifact and a digest of the files read, and never replaces the result of the file. A mydumper backup on disk is not verifiable. Only the restore level is a test restore: the integrity level reads the artifact and loads nothing, and the result for an archived copy does not satisfy backup-verification-registered-proven, which asks for a passed test restore of the registered file itself. backup-verification (the verification after each backup) is not read.
// @Description Required grant: db-backup; the restore level also db-restore
// @Tags ClusterBackups
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param backupID path string true "Backup ID"
// @Success 200 {object} cluster.BackupVerificationStart "Backup verification started"
// @Failure 400 {string} string "Invalid request or backup not verifiable"
// @Failure 403 {string} string "No valid ACL, or the restore level without db-restore"
// @Failure 409 {string} string "Backup or verification running"
// @Failure 500 {string} string "Verification not started"
// @Router /api/clusters/{clusterName}/backups/{backupID}/verify [post]
//
// Two handlers on one implementation: swag documents a handler's parameters on each of its
// routes, and {level} exists on the second route only.
func (repman *ReplicationManager) handlerMuxClusterBackupVerifyDefault(w http.ResponseWriter, r *http.Request) {
	repman.handlerMuxClusterBackupVerify(w, r)
}

// handlerMuxClusterBackupVerifyLevel starts verification at an explicit level.
// @Summary Verify a backup by ID and level
// @Description Starts the verification of a logical backup in the background: integrity reads it as a restore would, restore also loads it into backup-verification-host. A mysqldump backup whose file is on disk is verified from the file; the result is in the backup's verification field. A mysqldump or mydumper backup kept only in its restic archive is verified from the copy fetched from its snapshot into a staging directory (the integrity level reads it, the restore level loads it into backup-verification-host; for mydumper that load is made in-process by replication-manager, not by myloader, and its notes say what it does not do); the result is in the backup's archiveVerification field, with the archive, the snapshot, the artifact and a digest of the files read, and never replaces the result of the file. A mydumper backup on disk is not verifiable. Only the restore level is a test restore: the integrity level reads the artifact and loads nothing, and the result for an archived copy does not satisfy backup-verification-registered-proven, which asks for a passed test restore of the registered file itself. backup-verification (the verification after each backup) is not read.
// @Description Required grant: db-backup; the restore level also db-restore
// @Tags ClusterBackups
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param backupID path string true "Backup ID"
// @Param level path string true "Verification level" Enums(integrity, restore)
// @Success 200 {object} cluster.BackupVerificationStart "Backup verification started"
// @Failure 400 {string} string "Invalid request or backup not verifiable"
// @Failure 403 {string} string "No valid ACL, or the restore level without db-restore"
// @Failure 409 {string} string "Backup or verification running"
// @Failure 500 {string} string "Verification not started"
// @Router /api/clusters/{clusterName}/backups/{backupID}/verify/{level} [post]
func (repman *ReplicationManager) handlerMuxClusterBackupVerifyLevel(w http.ResponseWriter, r *http.Request) {
	repman.handlerMuxClusterBackupVerify(w, r)
}

func (repman *ReplicationManager) handlerMuxClusterBackupVerify(w http.ResponseWriter, r *http.Request) {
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
	// the restore level loads the backup into a server (on a replica of the cluster, a
	// reseed): the grant of a reseed besides the route's db-backup. The level is read once,
	// in lower case, for the grant and the run.
	level := strings.ToLower(strings.TrimSpace(vars["level"]))
	effective := level
	if effective == "" {
		effective = mycluster.Conf.BackupVerificationLevel
	}
	if effective == config.ConstBackupVerificationLevelRestore {
		if u, ok := repman.requestACLUser(r, mycluster); !ok || !u.Grants[config.GrantDBRestore] {
			http.Error(w, "No db-restore grant: the restore level loads the backup into a server", http.StatusForbidden)
			return
		}
	}
	backupID, err := strconv.ParseInt(strings.TrimSpace(vars["backupID"]), 10, 64)
	if err != nil {
		http.Error(w, "Invalid backup ID", http.StatusBadRequest)
		return
	}

	started, err := mycluster.VerifyBackupByIDRun(backupID, level)
	if err != nil {
		switch {
		case errors.Is(err, cluster.ErrBackupInProgress), errors.Is(err, cluster.ErrBackupVerificationRunning):
			http.Error(w, err.Error(), http.StatusConflict)
		case errors.Is(err, cluster.ErrBackupInvalidID), errors.Is(err, cluster.ErrBackupNotFound), errors.Is(err, cluster.ErrBackupNotVerifiable), errors.Is(err, cluster.ErrBackupVerificationLevel):
			http.Error(w, err.Error(), http.StatusBadRequest)
		default:
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}

	w.Header().Set("Content-Type", "application/json")
	e := json.NewEncoder(w)
	e.SetIndent("", "\t")
	if err := e.Encode(started); err != nil {
		http.Error(w, "Encoding error", http.StatusInternalServerError)
		return
	}
}

// handlerMuxClusterBackupVerificationServer returns the state of backup-verification-host.
// @Summary Backup verification server state
// @Description Connects to backup-verification-host and returns whether it is a replica of the cluster, whether it is marked as a verification server (replication_manager_schema.backup_verification_server), and the schemas it holds. An unmarked server without schemas is marked on its first test restore.
// @Description Required grant: db-backup
// @Tags ClusterBackups
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {object} cluster.BackupVerificationServerState "Verification server state"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Verification server not reachable"
// @Router /api/clusters/{clusterName}/backups/verification-server [get]
func (repman *ReplicationManager) handlerMuxClusterBackupVerificationServer(w http.ResponseWriter, r *http.Request) {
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
	state, err := mycluster.GetBackupVerificationServerState()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(state); err != nil {
		http.Error(w, "Encoding error", http.StatusInternalServerError)
	}
}

// handlerMuxClusterBackupVerificationServerMark marks backup-verification-host as a verification server.
// @Summary Mark the backup verification server
// @Description Marks the external backup-verification-host as a verification server (replication_manager_schema.backup_verification_server): a test restore then drops there the schemas the backup holds. A replica of the cluster is not marked.
// @Description Required grant: db-backup and db-restore
// @Tags ClusterBackups
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {object} cluster.BackupVerificationServerState "Verification server state after the mark"
// @Failure 403 {string} string "No valid ACL, or no db-restore grant"
// @Failure 500 {string} string "Mark failed"
// @Router /api/clusters/{clusterName}/backups/verification-server/mark [post]
func (repman *ReplicationManager) handlerMuxClusterBackupVerificationServerMark(w http.ResponseWriter, r *http.Request) {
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
	// the mark lets the test restore drop schemas there: the grant of the restore level
	u, ok := repman.requestACLUser(r, mycluster)
	if !ok || !u.Grants[config.GrantDBRestore] {
		http.Error(w, "No db-restore grant: a marked server loses the schemas a test restore loads", http.StatusForbidden)
		return
	}
	if err := mycluster.MarkBackupVerificationServer(u.User); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	state, err := mycluster.GetBackupVerificationServerState()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(state); err != nil {
		http.Error(w, "Encoding error", http.StatusInternalServerError)
	}
}

// handlerMuxClusterBackupDiscover lists the backups placed in the servers' backup folders without metadata.
// @Summary Discover the backups of the backup folders
// @Description Starts, in the background, the scan of each server's backup folder that lists the logical backups (mysqldump files, splitdump and mydumper folders) no metadata describes, copied there by hand or by another tool, as candidates with their cheap checks (GET /backups/candidates). It registers nothing: a candidate is registered with POST /backups/register. A candidate that could not be read is checked again. Refused while a backup of the cluster runs.
// @Description Required grant: db-backup
// @Tags ClusterBackups
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 202 {object} map[string]interface{} "Backup discovery started"
// @Failure 403 {string} string "No valid ACL, or no db-backup grant"
// @Failure 409 {string} string "A backup of the cluster is running"
// @Failure 500 {string} string "Discovery not started"
// @Router /api/clusters/{clusterName}/backups/discover [post]
func (repman *ReplicationManager) handlerMuxClusterBackupDiscover(w http.ResponseWriter, r *http.Request) {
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
	// the discovery may unregister the discovered backups whose artifact has gone: db-backup,
	// checked here (the ACL rules fall back from /backups/ to the list's /backups rule)
	if u, ok := repman.requestACLUser(r, mycluster); !ok || !u.Grants[config.GrantDBBackup] {
		http.Error(w, "No db-backup grant", http.StatusForbidden)
		return
	}
	// in the background: the cheap checks read the start of each new dump, never within a request
	if err := mycluster.StartBackupDiscovery(); err != nil {
		if errors.Is(err, cluster.ErrBackupDiscoveryInBackup) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	if err := json.NewEncoder(w).Encode(map[string]interface{}{"message": "Backup discovery started"}); err != nil {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API encoding error %s", err)
	}
}

// handlerMuxClusterBinlogCopies returns what each server's backup directory holds of its logs.
// @Summary Log copies in the backup directories
// @Description Returns, per server, the binary log copies its backup directory holds (binary-logs.meta.json, backup-binlogs): their number, the lowest and highest binlog, the time of their first events, and their size.
// @Description Required grant: cluster-show-backups
// @Tags ClusterBackups
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {array} cluster.BinlogCopies "Log copies per server"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/backups/binlog-copies [get]
func (repman *ReplicationManager) handlerMuxClusterBinlogCopies(w http.ResponseWriter, r *http.Request) {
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
	if err := json.NewEncoder(w).Encode(mycluster.GetBinlogCopies()); err != nil {
		http.Error(w, "Encoding error", http.StatusInternalServerError)
	}
}

// handlerMuxClusterBackupCandidates returns what the backup discovery found.
// @Summary Backup discovery candidates and changes
// @Description Returns, per server, the artifacts of its backup folder no metadata describes, as its last discovery checked them (status backup, not-backup, incomplete, unchecked, unreadable or settling, with the reason, and the outcome of their last Register), and the registered discovered backups whose file changed since registered (WARN0249), with what changed.
// @Description Required grant: cluster-show-backups
// @Tags ClusterBackups
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {object} cluster.BackupDiscoveryView "Candidates per server and changed backups"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/backups/candidates [get]
func (repman *ReplicationManager) handlerMuxClusterBackupCandidates(w http.ResponseWriter, r *http.Request) {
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
	if err := json.NewEncoder(w).Encode(mycluster.GetBackupDiscovery()); err != nil {
		http.Error(w, "Encoding error", http.StatusInternalServerError)
	}
}

// backupRegisterRequest is the body of a Register: the candidate, and the time of a backup
// that records none.
type backupRegisterRequest struct {
	// Server is the URL (host:port) of the server whose backup folder holds the artifact
	Server string `json:"server"`
	// Path is the artifact, as the candidates list it
	Path string `json:"path"`
	// TakenAt (RFC 3339) is when the backup was taken, for one that records no time of its
	// own (a splitdump, a dump written with --skip-comments); refused for one that does
	TakenAt string `json:"takenAt,omitempty"`
}

// writeBackupRegisterError answers a refused Register, Register of a change or Unregister.
func writeBackupRegisterError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, cluster.ErrBackupNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, cluster.ErrBackupDiscoveryInBackup), errors.Is(err, cluster.ErrBackupDiscoveryRunning), errors.Is(err, cluster.ErrBackupVerificationRunning), errors.Is(err, cluster.ErrBackupAlreadyRegistered), errors.Is(err, cluster.ErrBackupUnchanged):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, cluster.ErrBackupNotABackup), errors.Is(err, cluster.ErrBackupNotRegisterable), errors.Is(err, cluster.ErrBackupNotDiscovered):
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// parseBackupTakenAt reads a Register's takenAt: RFC 3339, empty for none.
func parseBackupTakenAt(value string) (time.Time, error) {
	if strings.TrimSpace(value) == "" {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339, strings.TrimSpace(value))
}

// handlerMuxClusterBackupRegister registers a backup found in a backup folder.
// @Summary Register a discovered backup
// @Description Registers a candidate of the backup discovery, in the background: it is read to its end as a restore would read it and registered only if it is a proper backup (it holds a table and is complete); its fingerprint is recorded, replication-manager's metadata file written next to it, the backup file is not touched. The outcome is listed with the candidates (GET /backups/candidates). Refused at once for a candidate the discovery found is not a backup. takenAt sets the time of a backup that records none.
// @Description Required grant: db-backup
// @Tags ClusterBackups
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param body body backupRegisterRequest true "The candidate"
// @Success 202 {object} map[string]interface{} "Registration started"
// @Failure 400 {string} string "Invalid body or time"
// @Failure 403 {string} string "No valid ACL, or no db-backup grant"
// @Failure 409 {string} string "A backup, a discovery or a registration runs, or already registered"
// @Failure 422 {string} string "Not a backup, or can not be registered"
// @Failure 500 {string} string "Registration not started"
// @Router /api/clusters/{clusterName}/backups/register [post]
func (repman *ReplicationManager) handlerMuxClusterBackupRegister(w http.ResponseWriter, r *http.Request) {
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
	if u, ok := repman.requestACLUser(r, mycluster); !ok || !u.Grants[config.GrantDBBackup] {
		http.Error(w, "No db-backup grant", http.StatusForbidden)
		return
	}
	var req backupRegisterRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || strings.TrimSpace(req.Server) == "" || strings.TrimSpace(req.Path) == "" {
		http.Error(w, "Invalid body: server and path are required", http.StatusBadRequest)
		return
	}
	takenAt, err := parseBackupTakenAt(req.TakenAt)
	if err != nil {
		http.Error(w, "Invalid takenAt (RFC 3339): "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := mycluster.RegisterBackup(req.Server, req.Path, takenAt); err != nil {
		writeBackupRegisterError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	if err := json.NewEncoder(w).Encode(map[string]interface{}{"message": "Backup registration started", "path": req.Path}); err != nil {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API encoding error %s", err)
	}
}

// handlerMuxClusterBackupRegisterChange registers the change of a registered discovered backup.
// @Summary Register the change of a discovered backup
// @Description Registers the change of a registered discovered backup's file (WARN0249), in the background: the file as it is now is read to its end and checked as a new backup would be; on success its new fingerprint, position and size are recorded and the state clears, the backup keeping its id; refused, with the reason, if the change broke it. The backup file is not touched.
// @Description Required grant: db-backup
// @Tags ClusterBackups
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param backupID path int true "Backup ID"
// @Param body body backupRegisterRequest false "takenAt only, for a backup that records no time"
// @Success 202 {object} map[string]interface{} "Registration started"
// @Failure 400 {string} string "Invalid backup ID or time"
// @Failure 403 {string} string "No valid ACL, or no db-backup grant"
// @Failure 404 {string} string "Backup not found"
// @Failure 409 {string} string "Unchanged, or a backup, a discovery, a registration or a verification runs"
// @Failure 422 {string} string "Not a discovered backup"
// @Failure 500 {string} string "Registration not started"
// @Router /api/clusters/{clusterName}/backups/{backupID}/register [post]
func (repman *ReplicationManager) handlerMuxClusterBackupRegisterChange(w http.ResponseWriter, r *http.Request) {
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
	if u, ok := repman.requestACLUser(r, mycluster); !ok || !u.Grants[config.GrantDBBackup] {
		http.Error(w, "No db-backup grant", http.StatusForbidden)
		return
	}
	backupID, err := strconv.ParseInt(strings.TrimSpace(vars["backupID"]), 10, 64)
	if err != nil || backupID <= 0 {
		http.Error(w, "Invalid backup ID", http.StatusBadRequest)
		return
	}
	var req backupRegisterRequest
	if r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			http.Error(w, "Invalid body", http.StatusBadRequest)
			return
		}
	}
	takenAt, err := parseBackupTakenAt(req.TakenAt)
	if err != nil {
		http.Error(w, "Invalid takenAt (RFC 3339): "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := mycluster.RegisterBackupChange(backupID, takenAt); err != nil {
		writeBackupRegisterError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	if err := json.NewEncoder(w).Encode(map[string]interface{}{"message": "Backup change registration started", "id": backupID}); err != nil {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API encoding error %s", err)
	}
}

// backupArchiveRequest is the body of an archive of a registered backup (#2108).
type backupArchiveRequest struct {
	// RemoveOriginal removes the backup file once its snapshot holds it, whatever
	// backup-archive-remove-original
	RemoveOriginal bool `json:"removeOriginal"`
	// VerifyRestore runs a test restore of the backup first, on backup-verification-host:
	// the push is queued only when it passes
	VerifyRestore bool `json:"verifyRestore"`
}

// writeBackupArchiveError answers a refused archive of a registered backup.
func writeBackupArchiveError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, cluster.ErrBackupNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, cluster.ErrBackupArchiving), errors.Is(err, cluster.ErrBackupArchived), errors.Is(err, cluster.ErrBackupVerificationRunning), errors.Is(err, cluster.ErrBackupDiscoveryRunning), errors.Is(err, cluster.ErrBackupChangedSinceRegistered), errors.Is(err, cluster.ErrBackupJobRunning):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, cluster.ErrBackupNotDiscovered), errors.Is(err, cluster.ErrBackupArchiveUnavailable), errors.Is(err, cluster.ErrBackupVerificationFailed), errors.Is(err, cluster.ErrBackupNotVerifiable), errors.Is(err, cluster.ErrBackupNotABackup), errors.Is(err, cluster.ErrBackupDuplicateScheduled):
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// handlerMuxClusterBackupArchive archives a registered backup.
// @Summary Archive a registered backup
// @Description Queues the push of a registered backup's file in the restic task queue; its snapshot is recorded in the backup. removeOriginal removes the backup file once the snapshot holds it, whatever backup-archive-remove-original (a refusal is WARN0238). verifyRestore runs a test restore of the backup first, on backup-verification-host: the push is queued only when it passes, its result is the backup's verification. Refused for a backup already archived, changed since registered, being verified or registered, or whose last verification of its current file failed (unless verifyRestore).
// @Description Required grant: db-backup; db-restore too with verifyRestore
// @Tags ClusterBackups
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param backupID path int true "Backup ID"
// @Param body body backupArchiveRequest false "The options, both off by default"
// @Success 202 {object} map[string]interface{} "Archive started"
// @Failure 400 {string} string "Invalid backup ID or body"
// @Failure 403 {string} string "No valid ACL, or no db-backup (db-restore) grant"
// @Failure 404 {string} string "Backup not found"
// @Failure 409 {string} string "Already archived or being archived, changed since registered, or a verification or a registration runs"
// @Failure 422 {string} string "Not a registered backup, no archive, its last verification failed, or no test restore possible"
// @Failure 500 {string} string "Archive not started"
// @Router /api/clusters/{clusterName}/backups/{backupID}/archive [post]
func (repman *ReplicationManager) handlerMuxClusterBackupArchive(w http.ResponseWriter, r *http.Request) {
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
	u, ok := repman.requestACLUser(r, mycluster)
	if !ok || !u.Grants[config.GrantDBBackup] {
		http.Error(w, "No db-backup grant", http.StatusForbidden)
		return
	}
	backupID, err := strconv.ParseInt(strings.TrimSpace(vars["backupID"]), 10, 64)
	if err != nil || backupID <= 0 {
		http.Error(w, "Invalid backup ID", http.StatusBadRequest)
		return
	}
	var req backupArchiveRequest
	if r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			http.Error(w, "Invalid body", http.StatusBadRequest)
			return
		}
	}
	if req.VerifyRestore && !u.Grants[config.GrantDBRestore] {
		http.Error(w, "No db-restore grant: the test restore loads the backup into a server", http.StatusForbidden)
		return
	}
	if err := mycluster.ArchiveBackup(backupID, req.RemoveOriginal, req.VerifyRestore); err != nil {
		writeBackupArchiveError(w, err)
		return
	}
	message := "Backup archive queued"
	if req.VerifyRestore {
		message = "Backup test restore started, the archive is queued when it passes"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	if err := json.NewEncoder(w).Encode(map[string]interface{}{"message": message, "id": backupID}); err != nil {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API encoding error %s", err)
	}
}

// handlerMuxClusterBackupUnregister unregisters a discovered backup.
// @Summary Unregister a discovered backup
// @Description Unregisters a discovered backup: replication-manager's metadata file is removed, the backup file is left as it is and is listed as a candidate again. Clears its WARN0249. A backup replication-manager took is refused: delete it instead.
// @Description Required grant: db-backup
// @Tags ClusterBackups
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param backupID path int true "Backup ID"
// @Success 200 {object} map[string]interface{} "Backup unregistered"
// @Failure 400 {string} string "Invalid backup ID"
// @Failure 403 {string} string "No valid ACL, or no db-backup grant"
// @Failure 404 {string} string "Backup not found"
// @Failure 409 {string} string "A discovery, a registration or a verification runs"
// @Failure 422 {string} string "Not a discovered backup"
// @Failure 500 {string} string "Not unregistered"
// @Router /api/clusters/{clusterName}/backups/{backupID}/unregister [post]
func (repman *ReplicationManager) handlerMuxClusterBackupUnregister(w http.ResponseWriter, r *http.Request) {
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
	if u, ok := repman.requestACLUser(r, mycluster); !ok || !u.Grants[config.GrantDBBackup] {
		http.Error(w, "No db-backup grant", http.StatusForbidden)
		return
	}
	backupID, err := strconv.ParseInt(strings.TrimSpace(vars["backupID"]), 10, 64)
	if err != nil || backupID <= 0 {
		http.Error(w, "Invalid backup ID", http.StatusBadRequest)
		return
	}
	if err := mycluster.UnregisterBackup(backupID); err != nil {
		writeBackupRegisterError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]interface{}{"message": "Backup unregistered", "id": backupID}); err != nil {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API encoding error %s", err)
	}
}

// handlerMuxClusterBackupDelete handles deletion of a replication-manager-created non-restic backup by ID.
// @Summary Delete a backup by ID
// @Description Deletes a replication-manager-created non-restic backup for the specified cluster. A discovered backup is never deleted; unregister it instead.
// @Description Required grant: db-backup
// @Tags ClusterBackups
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param backupID path string true "Backup ID"
// @Success 200 {object} map[string]interface{} "Backup deleted"
// @Failure 400 {string} string "Invalid request"
// @Failure 409 {string} string "Backup running"
// @Failure 422 {string} string "Discovered backup: unregister it instead"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Delete failed"
// @Router /api/clusters/{clusterName}/backups/{backupID}/delete [post]
func (repman *ReplicationManager) handlerMuxClusterBackupDelete(w http.ResponseWriter, r *http.Request) {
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

	backupID := strings.TrimSpace(vars["backupID"])
	if backupID == "" {
		http.Error(w, "No backup ID", http.StatusBadRequest)
		return
	}
	backupIDInt, err := strconv.ParseInt(backupID, 10, 64)
	if err != nil {
		http.Error(w, "Invalid backup ID", http.StatusBadRequest)
		return
	}

	meta, err := mycluster.DeleteBackupByID(backupIDInt)
	if err != nil {
		switch {
		case errors.Is(err, cluster.ErrBackupInProgress), errors.Is(err, cluster.ErrBackupVerificationRunning):
			http.Error(w, err.Error(), http.StatusConflict)
			return
		case errors.Is(err, cluster.ErrBackupInvalidID), errors.Is(err, cluster.ErrBackupNotFound):
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		case errors.Is(err, cluster.ErrBackupDiscovered):
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		default:
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	e := json.NewEncoder(w)
	e.SetIndent("", "\t")
	if err := e.Encode(map[string]interface{}{
		"id":      meta.Id,
		"message": "Local backup deleted; restic snapshots retained",
	}); err != nil {
		http.Error(w, "Encoding error", http.StatusInternalServerError)
		return
	}
}

// handlerMuxClusterShardClusters handles the retrieval of shard clusters for a given cluster.
// @Summary Retrieve shard clusters for a specific cluster
// @Description This endpoint retrieves the shard clusters for the specified cluster.
// @Tags ClusterTopology
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {array} map[string]interface{} "List of shard clusters"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/shardclusters [get]
func (repman *ReplicationManager) handlerMuxClusterShardClusters(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		e := json.NewEncoder(w)
		e.SetIndent("", "\t")
		err := e.Encode(mycluster.ShardProxyGetShardClusters())
		if err != nil {
			http.Error(w, "Encoding error", http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxClusterQueryRules handles the retrieval of query rules for a given cluster.
// @Summary Retrieve query rules for a specific cluster
// @Description This endpoint retrieves the query rules for the specified cluster.
// @Tags Cluster
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {array} map[string]interface{} "List of query rules"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/queryrules [get]
func (repman *ReplicationManager) handlerMuxClusterQueryRules(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		e := json.NewEncoder(w)
		e.SetIndent("", "\t")
		err := e.Encode(mycluster.GetQueryRules())
		if err != nil {
			http.Error(w, "Encoding error", http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxClusterTop handles the retrieval of top metrics for a given cluster.
// @Summary Retrieve top metrics for a specific cluster
// @Description This endpoint retrieves the top metrics for the specified cluster.
// @Tags Cluster
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName query string false "Server Name"
// @Success 200 {object} map[string]interface{} "Top metrics"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/top [get]
func (repman *ReplicationManager) handlerMuxClusterTop(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		svname := r.URL.Query().Get("serverName")
		if svname != "" {
			node := mycluster.GetServerFromName(svname)
			if node == nil {
				http.Error(w, "Not a Valid Server!", http.StatusInternalServerError)
				return
			}
		}

		w.Header().Set("Content-Type", "application/json")
		e := json.NewEncoder(w)
		e.SetIndent("", "\t")
		err := e.Encode(mycluster.GetTopMetrics(svname))
		if err != nil {
			http.Error(w, "Encoding error", http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxSwitchSettings handles the switching of settings for a given cluster.
// @Summary Switch settings for a specific cluster
// @Description This endpoint switches the settings for the specified cluster.
// @Tags ClusterSettings
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param settingName path string true "Setting Name"
// @Param state path string false "Toggle state (on/off)"
// @Success 200 {string} string "Successfully switched setting"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/settings/actions/switch/{settingName} [post]
// @Router /api/clusters/{clusterName}/settings/actions/switch/{settingName}/{state} [post]
func (repman *ReplicationManager) handlerMuxSwitchSettings(w http.ResponseWriter, r *http.Request) {
	var value string
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	cName := vars["clusterName"]
	setting := vars["settingName"]

	// Should be handled with global settings
	serverScope := config.IsScope(setting, "server")
	if serverScope {
		r.URL.Path = strings.Replace(r.URL.Path, "/api/clusters/"+vars["clusterName"], "/api/clusters/", 1)
		repman.handlerMuxSwitchGlobalSettings(w, r)
		return
	}

	if v, ok := vars["state"]; ok {
		value = strings.ToLower(v)
		if value != "on" && value != "off" {
			http.Error(w, "Invalid state. Only accept on/off", http.StatusBadRequest)
			return
		}
	}

	mycluster := repman.getClusterByName(cName)
	if mycluster != nil {
		valid, _ := repman.IsValidClusterACL(r, mycluster)
		if valid {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "API receive switch setting %s", setting)
			if err := repman.recordReplStreamAccount(mycluster, setting, value, true, repman.requestCloud18Account(r)); err != nil {
				http.Error(w, err.Error(), http.StatusForbidden)
				return
			}
			if value == "" {
				err := repman.switchClusterSettings(mycluster, setting)
				if err != nil {
					if err.Error() == "setting not found" {
						http.Error(w, "Setting Not Found", http.StatusNotImplemented)
						return
					}
					code := http.StatusBadRequest
					if errors.Is(err, errImmutableGlobalSetting) || errors.Is(err, errOrchestratorBlockSetting) {
						code = http.StatusConflict
					}
					http.Error(w, fmt.Sprintf("Failed to switch value for %s: %s", setting, err.Error()), code)
					return
				}
			} else {
				err := repman.setClusterSetting(mycluster, setting, value)
				if err != nil {
					code := http.StatusBadRequest
					if errors.Is(err, cluster.ErrCredentialChangeRefused) || errors.Is(err, errImmutableGlobalSetting) || errors.Is(err, errOrchestratorBlockSetting) || errors.Is(err, cluster.ErrOrchestratorChangeWithServices) {
						code = http.StatusConflict
					}
					http.Error(w, fmt.Sprintf("Failed to set value for %s: %s", setting, err.Error()), code)
					return
				}
			}
		} else {
			http.Error(w, fmt.Sprintf("User doesn't have required ACL for %s in cluster %s", setting, vars["clusterName"]), http.StatusForbidden)
			return
		}

	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}

}

func (repman *ReplicationManager) switchClusterSettings(mycluster *cluster.Cluster, setting string) error {
	if err := immutableClusterSetting(mycluster, setting); err != nil {
		return err
	}
	switch setting {
	case "verbose":
		mycluster.SwitchVerbosity()
	case "failover-mode":
		mycluster.SwitchInteractive()
	case "failover-readonly-state":
		mycluster.SwitchReadOnly()
	case "failover-restart-unsafe":
		mycluster.SwitchFailoverRestartUnsafe()
	case "failover-at-sync":
		mycluster.SwitchFailSync()
	case "failover-divergent-data":
		mycluster.SwitchFailoverDivergentData()
	case "force-slave-no-gtid-mode":
		mycluster.SwitchForceSlaveNoGtid()
	case "switchover-lower-release":
		mycluster.SwitchFailoverLowerRelease()
	case "failover-event-status":
		mycluster.SwitchFailoverEventStatus()
	case "failover-event-scheduler":
		mycluster.SwitchFailoverEventScheduler()
	case "delay-stat-capture":
		mycluster.SwitchDelayStatCapture()
	case "print-delay-stat":
		mycluster.SwitchPrintDelayStat()
	case "print-delay-stat-history":
		mycluster.SwitchPrintDelayStatHistory()
	case "failover-check-delay-stat":
		mycluster.SwitchFailoverCheckDelayStat()
	case "autorejoin":
		mycluster.SwitchRejoin()
	case "autoseed":
		mycluster.SwitchAutoseed()
	case "autorejoin-backup-binlog":
		mycluster.SwitchRejoinBackupBinlog()
	case "autorejoin-flashback":
		mycluster.SwitchRejoinFlashback()
	case "autorejoin-async-flashback-drop-binlog":
		mycluster.SwitchRejoinAsyncFlashbackDropBinlog()
	case "autorejoin-flashback-on-sync":
		mycluster.SwitchRejoinSemisync()
	case "autorejoin-flashback-on-unsync": //?????
	case "autorejoin-slave-positional-heartbeat":
		mycluster.SwitchRejoinPseudoGTID()
	case "autorejoin-zfs-flashback":
		mycluster.SwitchRejoinZFSFlashback()
	case "autorejoin-mysqldump":
		mycluster.SwitchRejoinDump()
	case "autorejoin-logical-backup":
		mycluster.SwitchRejoinLogicalBackup()
	case "autorejoin-physical-backup":
		mycluster.SwitchRejoinPhysicalBackup()
	case "autorejoin-force-restore":
		mycluster.SwitchRejoinForceRestore()
	case "switchover-at-sync":
		mycluster.SwitchSwitchoverSync()
	case "switchover-lock-user-on-freeze":
		mycluster.SwitchSwitchoverLockUserOnFreeze()
	case "check-replication-filters":
		mycluster.SwitchCheckReplicationFilters()
	case "check-replication-state":
		mycluster.SwitchRplChecks()
	case "failover-falsepositive-heartbeat":
		mycluster.SwitchCheckFalsePositiveHeartbeat()
	case "scheduler-db-servers-logical-backup":
		mycluster.SwitchSchedulerBackupLogical()
	case "scheduler-db-servers-physical-backup":
		mycluster.SwitchSchedulerBackupPhysical()
	case "scheduler-db-servers-logs":
		mycluster.SwitchSchedulerDatabaseLogs()
	case "scheduler-jobs-ssh":
		mycluster.SwitchSchedulerDbJobsSsh()
	case "scheduler-db-servers-logs-table-rotate":
		mycluster.SwitchSchedulerDatabaseLogsTableRotate()
	case "scheduler-rolling-restart":
		mycluster.SwitchSchedulerRollingRestart()
	case "scheduler-rolling-reprov":
		mycluster.SwitchSchedulerRollingReprov()
	case "scheduler-db-servers-optimize":
		mycluster.SwitchSchedulerDatabaseOptimize()
	case "scheduler-db-servers-analyze":
		mycluster.SwitchSchedulerDatabaseAnalyze()
	case "scheduler-alert-disable":
		mycluster.SwitchSchedulerAlertDisable()
	case "scheduler-rotate-passwords":
		mycluster.SwitchSchedulerRotatePasswords()
	case "monitor-app-product":
		mycluster.SwitchMonitorAppProduct()
	case "prov-app-ipv6-forward":
		mycluster.SwitchProvAppIPv6Forward()
	case "graphite-metrics":
		mycluster.SwitchGraphiteMetrics()
	case "graphite-embedded":
		mycluster.SwitchGraphiteEmbedded()
	case "graphite-whitelist":
		mycluster.SwitchGraphiteMetrics()
	case "graphite-blacklist":
		mycluster.SwitchGraphiteBlacklist()
	case "monitoring-performance-schema":
		mycluster.SwitchMonitorPFS()
	case "monitoring-performance-schema-mutex":
		mycluster.SwitchMonitorPFSMutex()
	case "monitoring-performance-schema-latch":
		mycluster.SwitchMonitorPFSLatch()
	case "monitoring-performance-schema-memory":
		mycluster.SwitchMonitorPFSMemory()
	case "monitoring-performance-schema-instruments":
		mycluster.SwitchMonitorPFSInstruments()
	case "monitoring-performance-schema-queries":
		mycluster.SwitchMonitorPFSQueries()
	case "monitoring-performance-schema-queries-explain":
		mycluster.SwitchMonitorPFSQueriesExplain()
	case "shardproxy-copy-grants":
		mycluster.SwitchProxysqlCopyGrants()
	case "proxysql-copy-grants":
		mycluster.SwitchProxysqlCopyGrants()
	case "proxysql-bootstrap-users":
		mycluster.SwitchProxysqlCopyGrants()
	case "proxysql-bootstrap-variables":
		mycluster.SwitchProxysqlBootstrapVariables()
	case "proxysql-bootstrap-hostgroups":
		mycluster.SwitchProxysqlBootstrapHostgroups()
	case "proxysql-bootstrap-servers":
		mycluster.SwitchProxysqlBootstrapServers()
	case "proxysql-bootstrap-query-rules":
		mycluster.SwitchProxysqlBootstrapQueryRules()
	case "proxysql-bootstrap":
		mycluster.SwitchProxysqlBootstrap()
	case "proxysql":
		mycluster.SwitchProxySQL()
	case "haproxy-api-bootstrap-servers":
		mycluster.SwitchHaproxyAPIBootstrapServers()
	case "maxscale":
		mycluster.SwitchMaxscaleProxy()
	case "maxscale-rest-api":
		mycluster.SwitchMaxscaleRestApi()
	case "maxscale-disable-monitor":
		mycluster.SwitchMaxscaleDisableMonitor()
	case "maxscale-server-match-port":
		mycluster.SwitchMaxscaleServerMatchPort()
	case "maxscale-binlog":
		mycluster.SwitchMaxscaleBinlog()
	case "failover-falsepositive-maxscale":
		mycluster.SwitchFailoverFalsePositiveMaxscale()
	case "proxy-servers-read-on-master":
		mycluster.SwitchProxyServersReadOnMaster()
	case "proxy-servers-read-on-master-no-slave":
		mycluster.SwitchProxyServersReadOnMasterNoSlave()
	case "proxy-servers-backend-compression":
		mycluster.SwitchProxyServersBackendCompression()
	case "database-heartbeat":
		mycluster.SwitchTraffic()
	case "database-heartbeat-staging":
		mycluster.SwitchTrafficStaging()
	case "test":
		mycluster.SwitchTestMode()
	case "prov-net-cni":
		mycluster.SwitchProvNetCNI()
	case "prov-kube-image-force-pull":
		mycluster.Conf.ProvKubeImageForcePull = !mycluster.Conf.ProvKubeImageForcePull
	case "prov-db-config":
		mycluster.Conf.ProvDBConfig = !mycluster.Conf.ProvDBConfig
	case "prov-db-config-preserve":
		mycluster.Conf.ProvDBConfigPreserve = !mycluster.Conf.ProvDBConfigPreserve
	case "prov-db-config-single-file":
		mycluster.Conf.ProvDBConfigSingleFile = !mycluster.Conf.ProvDBConfigSingleFile
	case "prov-db-config-series-filter":
		mycluster.Conf.ProvDBConfigSeriesFilter = !mycluster.Conf.ProvDBConfigSeriesFilter
	case "prov-db-start-fetch-config":
		mycluster.Conf.ProvDbStartFetchConfig = !mycluster.Conf.ProvDbStartFetchConfig
		mycluster.CheckNeedConfigFetch()
	case "prov-proxy-start-fetch-config":
		mycluster.Conf.ProvProxyStartFetchConfig = !mycluster.Conf.ProvProxyStartFetchConfig
		mycluster.CheckNeedConfigFetch()
	case "prov-proxy-single-failover":
		mycluster.Conf.ProvProxySingleFailover = !mycluster.Conf.ProvProxySingleFailover
	case "prov-db-apply-dynamic-config":
		if err := mycluster.SwitchDBApplyDynamicConfig(); err != nil {
			return err
		}
	case "prov-auto-update-compliance":
		mycluster.Conf.ProvAutoUpdateCompliance = !mycluster.Conf.ProvAutoUpdateCompliance
	case "prov-db-compliance-auto-agree":
		mycluster.Conf.ProvDBComplianceAutoAgree = !mycluster.Conf.ProvDBComplianceAutoAgree
	case "prov-db-create-replication-user":
		mycluster.Conf.ProvDBCreateReplicationUser = !mycluster.Conf.ProvDBCreateReplicationUser
	case "prov-db-dynamic-resource":
		if err := mycluster.SwitchProvDBDynamicResource(); err != nil {
			return err
		}
	case "prov-app-dynamic-resource":
		mycluster.Conf.ProvAppDynamicResource = !mycluster.Conf.ProvAppDynamicResource
	case "app-config-in-section":
		mycluster.Conf.AppConfigInSection = !mycluster.Conf.AppConfigInSection
	case "replication-use-ssl":
		mycluster.Conf.ReplicationSSL = !mycluster.Conf.ReplicationSSL
	case "prov-db-docker-run-args-limit":
		mycluster.Conf.ProvDBDockerRunArgsLimit = !mycluster.Conf.ProvDBDockerRunArgsLimit
	case "prov-db-docker-engines-bundle":
		mycluster.Conf.ProvDbDockerEnginesBundle = !mycluster.Conf.ProvDbDockerEnginesBundle
	case "prov-db-columnstore-threads":
		mycluster.Conf.ProvDbColumnstoreThreads = !mycluster.Conf.ProvDbColumnstoreThreads
	case "prov-db-columnstore-disk-aggregation":
		mycluster.Conf.ProvDbColumnstoreDiskAggregation = !mycluster.Conf.ProvDbColumnstoreDiskAggregation
	case "prov-db-columnstore-disk-join":
		mycluster.Conf.ProvDbColumnstoreDiskJoin = !mycluster.Conf.ProvDbColumnstoreDiskJoin
	case "prov-orchestrator-deployment-upgrade-on-start":
		mycluster.Conf.ProvOrchestratorDeploymentUpgradeOnStart = !mycluster.Conf.ProvOrchestratorDeploymentUpgradeOnStart
	case "prov-db-upgrade-major-reprov":
		mycluster.Conf.ProvDbUpgradeMajorReprov = !mycluster.Conf.ProvDbUpgradeMajorReprov
	case "prov-docker-daemon-private":
		mycluster.SwitchProvDockerDaemonPrivate()
	case "prov-object-allow-overwrite":
		mycluster.Conf.ProvObjectAllowOverwrite = !mycluster.Conf.ProvObjectAllowOverwrite
	case "backup-restic-aws":
		mycluster.SwitchBackupResticAws()
	case "backup-restic":
		mycluster.SwitchBackupRestic()
	case "backup-restic-purge-prune":
		mycluster.Conf.BackupResticPurgePrune = !mycluster.Conf.BackupResticPurgePrune
	case "backup-restic-purge-prune-compact":
		mycluster.Conf.BackupResticPurgePruneCompact = !mycluster.Conf.BackupResticPurgePruneCompact
	case "backup-restic-purge-prune-repack-cacheable-only":
		mycluster.Conf.BackupResticPurgePruneRepackCacheableOnly = !mycluster.Conf.BackupResticPurgePruneRepackCacheableOnly
	case "backup-restic-purge-prune-repack-small":
		mycluster.Conf.BackupResticPurgePruneRepackSmall = !mycluster.Conf.BackupResticPurgePruneRepackSmall
	case "backup-restic-purge-prune-repack-uncompressed":
		mycluster.Conf.BackupResticPurgePruneRepackUncompressed = !mycluster.Conf.BackupResticPurgePruneRepackUncompressed
	case "backup-restic-allow-unsafe-mount":
		mycluster.Conf.BackupResticAllowUnsafeMount = !mycluster.Conf.BackupResticAllowUnsafeMount
		if mycluster.ResticManager != nil {
			mycluster.ResticManager.AllowUnsafeMount = mycluster.Conf.BackupResticAllowUnsafeMount
		}
	case "backup-restic-mount-allow-other":
		mycluster.Conf.BackupResticMountAllowOther = !mycluster.Conf.BackupResticMountAllowOther
	case "backup-restic-mount-no-default-permissions":
		mycluster.Conf.BackupResticMountNoDefaultPermissions = !mycluster.Conf.BackupResticMountNoDefaultPermissions
	case "backup-restic-mount-owner-root":
		mycluster.Conf.BackupResticMountOwnerRoot = !mycluster.Conf.BackupResticMountOwnerRoot
	case "backup-restic-mount-no-lock":
		mycluster.Conf.BackupResticMountNoLock = !mycluster.Conf.BackupResticMountNoLock
	case "backup-restic-mount-quiet":
		mycluster.Conf.BackupResticMountQuiet = !mycluster.Conf.BackupResticMountQuiet
	case "backup-binlogs":
		mycluster.SwitchBackupBinlogs()
	case "compress-backups":
		mycluster.SwitchCompressBackups()
	case "backup-reseed-remote-decompress":
		mycluster.Conf.BackupReseedRemoteDecompress = !mycluster.Conf.BackupReseedRemoteDecompress
	case "backup-split-mysql-user":
		mycluster.Conf.BackupSplitMysqlUser = !mycluster.Conf.BackupSplitMysqlUser
	case "backup-restore-mysql-user":
		mycluster.Conf.BackupRestoreMysqlUser = !mycluster.Conf.BackupRestoreMysqlUser
	case "backup-mysqldump-splitdump":
		mycluster.Conf.BackupMysqldumpSplitDump = !mycluster.Conf.BackupMysqldumpSplitDump
	case "backup-splitdump-create-databases":
		mycluster.Conf.BackupSplitdumpCreateDatabases = !mycluster.Conf.BackupSplitdumpCreateDatabases
	case "backup-restore-definer-strict":
		mycluster.Conf.BackupRestoreDefinerStrict = !mycluster.Conf.BackupRestoreDefinerStrict
	case "backup-check-free-space":
		mycluster.Conf.BackupCheckFreeSpace = !mycluster.Conf.BackupCheckFreeSpace
	case "backup-snapshot":
		mycluster.Conf.BackupSnapshot = !mycluster.Conf.BackupSnapshot
	case "backup-snapshot-unmount":
		mycluster.Conf.BackupSnapshotUnmount = !mycluster.Conf.BackupSnapshotUnmount
	case "backup-estimate-size":
		mycluster.Conf.BackupEstimateSize = !mycluster.Conf.BackupEstimateSize
	case "backup-restic-purge-oldest-on-disk-space":
		mycluster.Conf.BackupResticPurgeOldestOnDiskSpace = !mycluster.Conf.BackupResticPurgeOldestOnDiskSpace
	case "backup-encryption":
		mycluster.Conf.BackupEncryption = !mycluster.Conf.BackupEncryption
		// Encryption turns secret versioning on: record the current root
		// password on the next tick.
		mycluster.MarkSecretVersionStoreDirty()
	case "monitoring-pause":
		mycluster.SwitchMonitoringPause()
	case "monitoring-save-config":
		mycluster.SwitchMonitoringSaveConfig()
	case "monitoring-secret-versioning":
		// the secret store records the credentials from the next tick (#2050)
		mycluster.Conf.MonitoringSecretVersioning = !mycluster.Conf.MonitoringSecretVersioning
		mycluster.MarkSecretVersionStoreDirty()
	case "monitoring-queries":
		mycluster.SwitchMonitoringQueries()
	case "monitoring-scheduler":
		mycluster.SwitchMonitoringScheduler()
	case "monitoring-schema-change":
		mycluster.SwitchMonitoringSchemaChange()
	case "replication-plugin-feed-enabled":
		// the feed's start and stop: the single switch, its TOML follows it (syncReplicationFeed)
		mycluster.Conf.ReplicationPluginFeedEnabled = !mycluster.Conf.ReplicationPluginFeedEnabled
	case "replication-plugin-publish-enabled":
		// the S3 stream's capture start and stop, its TOML follows it (syncReplicationPublish)
		mycluster.Conf.ReplicationPluginPublishEnabled = !mycluster.Conf.ReplicationPluginPublishEnabled
	case "replication-plugin-load-pk-order":
		// one writer at a time per load table of a version; the plugin TOMLs follow
		if err := mycluster.SwitchReplicationPluginLoadPkOrder(); err != nil {
			return err
		}
	case "replication-plugin-columnstore-cpimport":
		// a ColumnStore index's versions loaded by cpimport on the database node; the plugin TOMLs follow
		if err := mycluster.SwitchReplicationPluginColumnstoreCpimport(); err != nil {
			return err
		}
	case "replication-plugin-init-lanes":
		// an init's source read in lanes of its driving key at once; the plugin TOMLs follow
		if err := mycluster.SwitchReplicationPluginInitLanes(); err != nil {
			return err
		}
	case "replication-plugin-manticore-per-partition":
		// a partitioned Manticore index: one real-time table per partition; the plugin TOMLs follow
		if err := mycluster.SetReplicationPluginManticorePerPartition(!mycluster.Conf.ReplicationPluginManticorePerPartition); err != nil {
			return err
		}
	case "replication-plugin-index-pk-only":
		// a denormalized index's target with its primary key only (at its next build); the plugin TOMLs follow
		if err := mycluster.SwitchReplicationPluginIndexPkOnly(); err != nil {
			return err
		}
	case "replication-plugin-load-pk-rebuild":
		// a version's InnoDB load tables rebuilt in primary-key order before their exchange; the plugin TOMLs follow
		if err := mycluster.SwitchReplicationPluginLoadPkRebuild(); err != nil {
			return err
		}
	case "replication-plugin-feed-create-source-objects":
		// the feed may create its publication and slot on the source: a change of the client's database (F1)
		mycluster.Conf.ReplicationPluginFeedCreateSourceObjects = !mycluster.Conf.ReplicationPluginFeedCreateSourceObjects
	case "monitoring-schema-columns":
		mycluster.SwitchMonitoringSchemaColumns()
	case "monitoring-schema-indexes":
		mycluster.SwitchMonitoringSchemaIndexes()
	case "monitoring-schema-events":
		mycluster.SwitchMonitoringSchemaEvents()
	case "monitoring-schema-scheduler":
		mycluster.SwitchMonitoringSchemaScheduler()
	case "monitoring-checksum-scheduler":
		mycluster.SwitchMonitoringChecksumScheduler()
	case "monitoring-schema-on-replicas":
		mycluster.SwitchMonitoringSchemaOnReplicas()
	case "monitoring-capture":
		mycluster.SwitchMonitoringCapture()
	case "monitoring-innodb-status":
		mycluster.SwitchMonitoringInnoDBStatus()
	case "monitoring-variable-diff":
		mycluster.SwitchMonitoringVariableDiff()
	case "monitoring-variable-change":
		mycluster.Conf.MonitorVariableChange = !mycluster.Conf.MonitorVariableChange
	case "monitoring-processlist":
		mycluster.SwitchMonitoringProcesslist()
	case "monitoring-processlist-inactive":
		mycluster.SwitchMonitoringProcesslistInactive()
	case "monitoring-processlist-transactions":
		mycluster.SwitchMonitoringProcesslistTransactions()
	case "monitoring-processlist-information-schema":
		mycluster.SwitchMonitoringProcesslistInformationSchema()
	case "force-slave-readonly":
		mycluster.SwitchForceSlaveReadOnly()
	case "force-binlog-row":
		mycluster.SwitchForceBinlogRow()
	case "force-slave-semisync":
		mycluster.SwitchForceSlaveSemisync()
	// force-slave-heartbeat is the key (the GUI sends it, #2208); the capital H was the only
	// spelling matched before: kept for API scripts that sent it, to drop at the next major
	case "force-slave-heartbeat", "force-slave-Heartbeat":
		mycluster.SwitchForceSlaveHeartbeat()
	case "force-slave-gtid":
		mycluster.SwitchForceSlaveGtid()
	case "force-slave-gtid-mode-strict":
		mycluster.SwitchForceSlaveGtidStrict()
	case "force-slave-idempotent":
		mycluster.SwitchForceSlaveModeIdempotent()
	case "force-slave-strict":
		mycluster.SwitchForceSlaveModeStrict()
	case "force-slave-serialized":
		mycluster.SwitchForceSlaveParallelModeSerialized()
	case "force-slave-minimal":
		mycluster.SwitchForceSlaveParallelModeMinimal()
	case "force-slave-conservative":
		mycluster.SwitchForceSlaveParallelModeConservative()
	case "force-slave-optimistic":
		mycluster.SwitchForceSlaveParallelModeOptimistic()
	case "force-slave-aggressive":
		mycluster.SwitchForceSlaveParallelModeAggressive()
	case "force-binlog-compress":
		mycluster.SwitchForceBinlogCompress()
	case "force-binlog-annotate":
		mycluster.SwitchForceBinlogAnnotate()
	case "force-binlog-slow-queries":
		mycluster.SwitchForceBinlogSlowqueries()
	case "log-sql-in-monitoring":
		mycluster.SwitchLogSQLInMonitoring()
	case "log-writer-election":
		mycluster.SwitchLogWriterElection()
	case "log-sst":
		mycluster.SwitchLogSST()
	case "log-heartbeat":
		mycluster.SwitchLogHeartbeat()
	case "log-config-load":
		mycluster.SwitchLogConfigLoad()
	case "log-git":
		mycluster.SwitchLogGit()
	case "log-support":
		mycluster.SwitchLogSupport()
	case "log-backup-stream":
		mycluster.SwitchLogBackupStream()
	case "log-orchestrator":
		mycluster.SwitchLogOrchestrator()
	case "log-vault":
		mycluster.SwitchLogVault()
	case "log-topology":
		mycluster.SwitchLogTopology()
	case "log-proxy":
		mycluster.SwitchLogProxy()
	case "proxysql-debug":
		mycluster.SwitchProxysqlDebug()
	case "haproxy-debug":
		mycluster.SwitchHaproxyDebug()
	case "proxyjanitor-debug":
		mycluster.SwitchProxyJanitorDebug()
	case "maxscale-debug":
		mycluster.SwitchMxsDebug()
	case "force-binlog-purge":
		mycluster.SwitchForceBinlogPurge()
	case "force-binlog-purge-on-restore":
		mycluster.SwitchForceBinlogPurgeOnRestore()
	case "force-binlog-purge-replicas":
		mycluster.SwitchForceBinlogPurgeReplicas()
	case "multi-master-concurrent-write":
		mycluster.SwitchMultiMasterConcurrentWrite()
	case "multi-master-ring-unsafe":
		mycluster.SwitchMultiMasterRingUnsafe()
	case "dynamic-topology":
		mycluster.SwitchDynamicTopology()
	case "replication-no-relay":
		mycluster.SwitchReplicationNoRelay()
	case "prov-db-force-write-config":
		mycluster.SwitchForceWriteConfig()
	case "backup-keep-until-valid":
		mycluster.SwitchBackupKeepUntilValid()
	case "backup-archive-remove-original":
		mycluster.SwitchBackupArchiveRemoveOriginal()
	case "backup-streaming":
		mycluster.SwitchBackupStreaming()
	case "backup-discovery":
		mycluster.SwitchBackupDiscovery()
	case "backup-verification":
		mycluster.SwitchBackupVerification()
	case "backup-verification-registered-proven":
		mycluster.SwitchBackupVerificationRegisteredProven()
	case "mail-smtp-tls-skip-verify":
		mycluster.Conf.SwitchMailSmtpTlsSkipVerify()
	case "alert-alertmanager":
		mycluster.Conf.AlertAlertmanager = !mycluster.Conf.AlertAlertmanager
	case "alert-alertmanager-tls-skip-verify":
		mycluster.Conf.AlertAlertmanagerTLSSkipVerify = !mycluster.Conf.AlertAlertmanagerTLSSkipVerify
	case "alert-telegram":
		mycluster.Conf.AlertTelegram = !mycluster.Conf.AlertTelegram
	case "cloud18-shared":
		mycluster.Conf.SwitchCloud18Shared()
	case "cloud18-marketplace-bau-client-storage":
		mycluster.Conf.SwitchCloud18MarketplaceBAUClientStorage()
	case "cloud18-open-dbops":
		mycluster.SwitchCloud18OpenDbops()
	case "cloud18-subscribed-dbops":
		mycluster.SwitchCloud18SubscribedDbops()
	case "cloud18-open-sysops":
		mycluster.SwitchCloud18OpenSysops()
	case "cloud18-alert":
		mycluster.Conf.SwitchCloud18Alert()
		if mycluster.Conf.Cloud18Alert {
			mycluster.LogSlack.Activate("cloud18", true)
		} else {
			mycluster.LogSlack.Deactivate("cloud18", true)
		}
	case "topology-staging":
		mycluster.SwitchTopologyStaging()
	case "analyze-use-persistent":
		mycluster.SwitchAnalyzeUsePersistent()
	case "backup-restic-repo-append-cluster":
		mycluster.Conf.BackupResticRepoAppendCluster = !mycluster.Conf.BackupResticRepoAppendCluster
	case "log-plugin":
		mycluster.Conf.LogPlugin = !mycluster.Conf.LogPlugin
	case "log-arbitration":
		mycluster.Conf.LogArbitration = !mycluster.Conf.LogArbitration
	case "onpremise-ssh":
		mycluster.Conf.OnPremiseSSH = !mycluster.Conf.OnPremiseSSH
	case "proxmox-api-insecure":
		mycluster.Conf.ProxmoxAPIInsecure = !mycluster.Conf.ProxmoxAPIInsecure
	case "prov-db-rolling-upgrade-host":
		mycluster.Conf.ProvDbRollingUpgradeHost = !mycluster.Conf.ProvDbRollingUpgradeHost
	case "db-log-rotate":
		mycluster.Conf.DBLogRotate = !mycluster.Conf.DBLogRotate
		// Nothing else notices this flag turning off -- close any writers
		// cached while it was on instead of leaving them open indefinitely
		// (mirrors the db-log-on-backup-storage case below).
		mycluster.CloseAllDBLogWriters()
	case "db-log-on-backup-storage":
		mycluster.Conf.DBLogOnBackupStorage = !mycluster.Conf.DBLogOnBackupStorage
		// Already-running tailers keep following whatever path they were opened
		// against; restart them so they pick up the new canonical location
		// instead of silently going stale until a repman restart (mirrors the
		// setClusterSetting case for this same setting).
		mycluster.RestartDBLogTailers()
	case "monitoring-binlog-events":
		mycluster.SwitchMonitorBinlogEvents()
	default:
		return errors.New("setting not found")
	}
	// the configurator renders the servers' config files from its own copy of the settings
	mycluster.RefreshConfigurator()
	mycluster.ConfigManager.SaveConfig(mycluster, false)
	return nil
}

// maxSettingBodyBytes bounds a setting value sent as the request body (a private key is a few KiB).
const maxSettingBodyBytes = 64 << 10

// settingValueFromBody returns the value of a set-setting request: the path's value, or, when it
// is empty and the request a POST, the request body (maxSettingBodyBytes at most). A private key
// or a long secret then never sits in a URL, which proxies and the panic recovery log (F10).
func settingValueFromBody(w http.ResponseWriter, r *http.Request, value string) (string, error) {
	if value != "" || r.Method != http.MethodPost || r.Body == nil {
		return value, nil
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSettingBodyBytes))
	if err != nil {
		return "", errors.New("setting value in the body: too large or unreadable")
	}
	return strings.TrimSpace(string(body)), nil
}

// handlerMuxSetSettings handles the setting of settings for a given cluster.
// @Summary Set settings for a specific cluster
// @Description This endpoint sets the settings for the specified cluster.
// @Description A credential setting is user:password, with a user and a password: in clear for db-servers-credential, replication-credential, proxysql-servers-credential, maxscale-servers-credential and shardproxy-servers-credential; encoded in base64 for backup-verification-credential, cloud18-dba-user-credentials and cloud18-sponsor-user-credentials (an empty value clears the verification and sponsor credentials). Any other value is refused with 400, the value never echoed.
// @Description With an empty settingValue (the path ending in a slash), a POST takes the value from the request body (64 KiB at most), for a value that must not sit in a URL.
// @Description On-premise SSH: onpremise-ssh-credential is user:password in base64, the password may be empty to connect with the private key; onpremise-ssh-private-key is in base64 either the absolute path of the key on the replication-manager host or the key itself (PEM / OpenSSH, no passphrase), which is written 0600 under the cluster's working directory, never in the config git, the setting then holding that path (send it as the POST body to .../set/onpremise-ssh-private-key/ so the key never sits in a URL); onpremise-ssh-port is the port; the onpremise-ssh-*-script settings are in base64 the absolute path of a local script. An on-premise SSH setting set in the configuration file under /etc, on the command line or in the environment is refused with 409.
// @Tags ClusterSettings
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param settingName path string true "Setting Name"
// @Param settingValue path string true "Setting Value"
// @Success 200 {string} string "Successfully set setting"
// @Failure 400 {string} string "A credential setting that is not user:password"
// @Failure 403 {string} string "No valid ACL"
// @Failure 409 {string} string "A credential change refused (no store keeps versions), or an on-premise SSH setting set in the immutable configuration"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/settings/actions/set/{settingName}/{settingValue} [post]
func (repman *ReplicationManager) handlerMuxSetSettings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	cName := vars["clusterName"]
	setting := vars["settingName"]
	value := ""
	if settingValue, ok := vars["settingValue"]; ok {
		// The GUI clears a text setting with the literal "{undefined}".
		if settingValue == "{undefined}" {
			settingValue = ""
		}
		value = settingValue
	}
	value, err := settingValueFromBody(w, r, value)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Should be handled with global settings
	serverScope := config.IsScope(setting, "server")
	if serverScope {
		repman.handlerMuxSetGlobalSettings(w, r)
		return
	}

	mycluster := repman.getClusterByName(cName)
	if mycluster != nil {
		valid, delegator := repman.IsValidClusterACL(r, mycluster)
		if valid && isExternalOpsSetting(setting) && delegator != "admin" && delegator != repman.Conf.Cloud18GitUser {
			// the external SysOps / DBOps drives invoicing: the admin's or the registered account's
			// assignment, not a cluster-settings right (#2371)
			http.Error(w, "Only the admin or the registered account sets "+setting, http.StatusForbidden)
			return
		}
		if valid && isExternalOpsSetting(setting) {
			// who changed an invoicing field, from what to what (#2371)
			old := mycluster.Conf.Cloud18ExternalSysOps + " (" + mycluster.Conf.Cloud18ExternalSysOpsStatus + ")"
			if setting == "cloud18-external-dbops" {
				old = mycluster.Conf.Cloud18ExternalDbOps + " (" + mycluster.Conf.Cloud18ExternalDbOpsStatus + ")"
			}
			repman.logSecurityEvent("cluster_external_ops_assigned", delegator, r.RemoteAddr,
				fmt.Sprintf("%s on cluster %s: %q -> %q", setting, mycluster.Name, old, strings.TrimSpace(value)))
		}
		if valid {
			if err := repman.recordReplStreamAccount(mycluster, setting, value, false, repman.requestCloud18Account(r)); err != nil {
				http.Error(w, err.Error(), http.StatusForbidden)
				return
			}
			err := repman.setClusterSetting(mycluster, setting, value)
			if err != nil {
				http.Error(w, "Failed to set cluster setting: "+err.Error(), setSettingErrorCode(err))
				return
			}

			if setting == "cloud18-dba-user-credentials" {
				err = repman.SendDBACredentialsMail(mycluster, "dbops", delegator)
				if err != nil {
					http.Error(w, "Error sending email :"+err.Error(), http.StatusInternalServerError)
					return
				}
			}
		} else {
			http.Error(w, fmt.Sprintf("User doesn't have required ACL for %s in cluster %s", setting, vars["clusterName"]), http.StatusForbidden)
			return
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxChangePlanUnits moves a cluster's technical resource RESERVATION (plan) for a
// unit by a relative delta, via cluster.ChangePlanUnits (validate + hook + persist).
// @Summary Change a cluster plan reservation by a delta
// @Description Moves the cluster's plan (technical resource reservation) for a unit (DBU/APU)
// @Description by a relative delta. Decrease is free down to the floor; increase is validated
// @Description (admin immutable lock; external claim hook) then applied and persisted.
// @Tags ClusterSettings
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param unit path string true "Plan unit: DBU or APU"
// @Param delta path int true "Relative change (e.g. -3 or 2)"
// @Success 200 {string} string "OK"
// @Failure 400 {string} string "delta must be an integer"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "error"
// @Router /api/clusters/{clusterName}/settings/actions/change-plan-units/{unit}/{delta} [post]
func (repman *ReplicationManager) handlerMuxChangePlanUnits(w http.ResponseWriter, r *http.Request) {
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
	delta, err := strconv.Atoi(vars["delta"])
	if err != nil {
		http.Error(w, "delta must be an integer", http.StatusBadRequest)
		return
	}
	if err := mycluster.ChangePlanUnits(cluster.PlanUnit(vars["unit"]), delta); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Write([]byte("OK"))
}

// handlerMuxSetCron handles the setting of cron jobs for a given cluster.
// @Summary Set cron jobs for a specific cluster
// @Description This endpoint sets the cron jobs for the specified cluster.
// @Tags ClusterSettings
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param settingName path string true "Setting Name"
// @Param settingValue path string true "Setting Value"
// @Success 200 {string} string "Successfully set cron job"
// @Failure 400 {string} string "Bad or refused cron pattern, or not a cluster cron setting (*-cron)"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/settings/actions/set-cron/{settingName}/{settingValue} [post]
func (repman *ReplicationManager) handlerMuxSetCron(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		setting := vars["settingName"]
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		if !isCronSetting(setting) {
			// this route sets a schedule; any other key goes through the settings routes and
			// their scope and ACL checks (a global key is the admin's)
			http.Error(w, "Not a cron setting: "+setting, http.StatusBadRequest)
			return
		}
		cronValue, err := url.QueryUnescape(vars["settingValue"])
		if err != nil {
			http.Error(w, "Bad cron pattern", http.StatusBadRequest)
			return
		}
		// a cron the setter refuses (scheduler-rotate-passwords-cron) keeps the former one
		if err := repman.setClusterSetting(mycluster, setting, cronValue); err != nil {
			http.Error(w, "Failed to set cron: "+err.Error(), http.StatusBadRequest)
		}
		return
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// isCronSetting: a cluster schedule key (every one is named *-cron), the only keys the
// set-cron route takes; never a global (scope server) key.
func isCronSetting(name string) bool {
	return strings.HasSuffix(name, "-cron") && !config.IsScope(name, "server")
}

func setIsActive(value string) *bool {
	val := strings.ToLower(value)

	switch val {
	case "on", "true":
		b := true
		return &b
	case "off", "false":
		b := false
		return &b
	case "":
		return nil // nil means no change
	default:
		return nil // any other value also means no change
	}
}

func applyIsActive(oldValue bool, isactive *bool) bool {
	if isactive == nil {
		return oldValue
	}
	return *isactive
}

// isNewClusterDefaultSetting: a cluster setting the global settings API sets as the default the
// new clusters inherit, never fanned out to the existing clusters: the app template repository,
// and the default orchestrator (prov-orchestrator, #2657).
func isNewClusterDefaultSetting(name string) bool {
	return isProvAppTemplateRepoSetting(name) || name == "prov-orchestrator"
}

func isProvAppTemplateRepoSetting(name string) bool {
	switch name {
	case "prov-app-template-repo",
		"prov-app-template-repo-branch",
		"prov-app-template-repo-user",
		"prov-app-template-repo-password",
		"prov-app-template-repo-timeout":
		return true
	default:
		return false
	}
}

func parseProvAppTemplateRepoTimeout(value string) (int, error) {
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		return 0, fmt.Errorf("invalid value for prov-app-template-repo-timeout: %q", value)
	}
	if parsed < 1 || parsed > 600 {
		return 0, fmt.Errorf("prov-app-template-repo-timeout must be between 1 and 600")
	}
	return parsed, nil
}

func normalizeCompressionOverride(value string) (string, error) {
	trimmed := strings.TrimSpace(strings.ToLower(value))
	if trimmed == "" || trimmed == "auto" {
		return "auto", nil
	}
	switch trimmed {
	case "1", "true", "yes", "y", "on":
		return "true", nil
	case "0", "false", "no", "n", "off":
		return "false", nil
	default:
		return "", fmt.Errorf("invalid compression override: %q", value)
	}
}

var resticSizePattern = regexp.MustCompile(`^[0-9]+([kKmMgGtTpPeE][bB]?)?$`)

func splitResticList(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return strings.FieldsFunc(value, func(r rune) bool {
		switch r {
		case ',', ' ', '\t', '\n', '\r':
			return true
		default:
			return false
		}
	})
}

func validateResticPurgePathList(value string) error {
	for _, item := range splitResticList(value) {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		if !filepath.IsAbs(trimmed) {
			return fmt.Errorf("backup-restic-purge-path must be absolute: %s", trimmed)
		}
	}
	return nil
}

func validateResticSizeValue(value, setting string) error {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	if !resticSizePattern.MatchString(trimmed) {
		return fmt.Errorf("invalid value for %s: %q", setting, value)
	}
	return nil
}

func resolveExecutablePath(value, setting string) (string, string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", "", nil
	}
	resolved := trimmed
	storeValue := trimmed
	if strings.ContainsRune(trimmed, filepath.Separator) {
		abs, err := filepath.Abs(trimmed)
		if err != nil {
			return "", "", fmt.Errorf("%s is invalid: %w", setting, err)
		}
		resolved = abs
		storeValue = abs
	} else {
		path, err := exec.LookPath(trimmed)
		if err != nil {
			return "", "", fmt.Errorf("%s not found in PATH: %s", setting, trimmed)
		}
		resolved = path
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", "", fmt.Errorf("%s not found at %s: %w", setting, resolved, err)
	}
	if info.Mode().Perm()&0111 == 0 {
		return "", "", fmt.Errorf("%s is not executable: %s", setting, resolved)
	}
	return resolved, storeValue, nil
}

// Only decode logged values for settings that are base64-decoded on input.
var base64LogValueSettings = map[string]struct{}{
	"alert-script":                        {},
	"alert-slack-url":                     {},
	"alert-teams-proxy-url":               {},
	"alert-teams-url":                     {},
	"backup-load-script":                  {},
	"backup-logical-post-script":          {},
	"backup-mydumper-options":             {},
	"backup-mydumper-regex":               {},
	"backup-myloader-options":             {},
	"backup-mysqlclient-options":          {},
	"backup-mysqldump-options":            {},
	"backup-physical-post-script":         {},
	"backup-restic-aws-access-secret":     {},
	"backup-restic-aws-endpoint":          {},
	"backup-restic-aws-prefix":            {},
	"backup-restic-local-repository":      {},
	"backup-restic-password":              {},
	"backup-restic-repository":            {},
	"backup-save-script":                  {},
	"backup-snapshot-script":              {},
	"backup-verification-host":            {},
	"cloud18-alert-slack-url":             {},
	"cloud18-dba-user-credentials":        {},
	"cloud18-gitlab-password":             {},
	"cloud18-sponsor-user-credentials":    {},
	"mail-smtp-password":                  {},
	"onpremise-ssh-db-job-script":         {},
	"onpremise-ssh-start-db-script":       {},
	"onpremise-ssh-start-proxy-script":    {},
	"onpremise-ssh-stop-proxy-script":     {},
	"onpremise-ssh-upgrade-db-script":     {},
	"prov-db-host-upgrade-script":         {},
	"prov-db-host-vmids":                  {},
	"prov-db-host-template":               {},
	"prov-proxy-host-template":            {},
	"prov-db-host-image-url":              {},
	"prov-db-host-image-checksum":         {},
	"proxmox-api-url":                     {},
	"topology-staging-post-detach-script": {},
	"topology-staging-refresh-script":     {},
}

func GetApiChangeLogFormat(name, value string) (string, []interface{}) {
	if slices.Contains(config.SecretKeys, name) {
		// every setting tagged secret, read from the tag (one list, T2): the API and the replay
		// of a peer's event log log the change, never the value (F10)
		return "API receive set setting %s to ****", []interface{}{name}
	}
	switch name {
	case "replication-credential", "db-servers-credential", "proxysql-servers-credential", "proxy-servers-backend-max-connections", "proxy-servers-backend-max-replication-lag", "maxscale-servers-credential", "shardproxy-servers-credential", "mail-smtp-password", "mail-smtp-user", "mail-to", "mail-from", "cloud18-gitlab-user", "cloud18-gitlab-password", "cloud18-domain-secret", "backup-restic-aws-access-key-id", "backup-restic-aws-access-secret", "backup-restic-password", "cloud18-dba-user-credentials", "cloud18-sponsor-user-credentials", "haproxy-password", "backup-verification-credential", "alert-slack-url", "cloud18-alert-slack-url", "alert-teams-url", "alert-teams-proxy-url", "proxmox-api-token", "alert-alertmanager-password", "alert-alertmanager-bearer-token", "alert-telegram-bot-token", "onpremise-ssh-credential", "onpremise-ssh-private-key", "replication-plugin-feed-cloud18-password", "replication-plugin-publish-cloud18-password":
		return "API receive set setting %s to ****", []interface{}{name}
	default:
		logValue := value
		if _, ok := base64LogValueSettings[name]; ok || config.IsProvActionScriptKey(name) {
			if decoded, ok := decodeBase64LogValue(value); ok {
				logValue = decoded
			}
		}
		return "API receive set setting %s to %s", []interface{}{name, logValue}
	}
}

func decodeBase64LogValue(value string) (string, bool) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", false
	}
	if len(trimmed)%4 != 0 {
		return "", false
	}
	for i := 0; i < len(trimmed); i++ {
		switch c := trimmed[i]; {
		case c >= 'A' && c <= 'Z':
		case c >= 'a' && c <= 'z':
		case c >= '0' && c <= '9':
		case c == '+' || c == '/' || c == '=':
		default:
			return "", false
		}
	}
	decoded, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil || len(decoded) == 0 {
		return "", false
	}
	if !utf8.Valid(decoded) {
		return "", false
	}
	decodedValue := strings.TrimSpace(string(decoded))
	if decodedValue == "" {
		return "", false
	}
	return decodedValue, true
}

// ErrInvalidCredentialFormat is the refusal of a user:password setting whose value is not one
// (HTTP 400). Its text never carries the value.
var ErrInvalidCredentialFormat = errors.New("invalid credential format")

// credentialSettings are the user:password settings of the settings API, each as the GUI sends
// it (SetCredentialsModal): base64 for the three keys decoded by their setter, the value in
// clear for the others. clearable: an empty value clears the credential (the Cloud18 sponsor
// user is cleared that way, the verification server is optional).
// passwordOptional: the password may be empty (the on-premise SSH user, with the private key).
var credentialSettings = map[string]struct{ base64, clearable, passwordOptional bool }{
	"db-servers-credential":            {},
	"replication-credential":           {},
	"proxysql-servers-credential":      {},
	"maxscale-servers-credential":      {},
	"shardproxy-servers-credential":    {},
	"backup-verification-credential":   {base64: true, clearable: true},
	"cloud18-dba-user-credentials":     {base64: true},
	"cloud18-sponsor-user-credentials": {base64: true, clearable: true},
	"onpremise-ssh-credential":         {base64: true, passwordOptional: true},
}

// checkCredentialSetting refuses a credential setting that is not user:password with a user
// and a password, once decoded the way its key is sent. A value in another encoding (a base64
// value where the clear one is expected) has no colon and is refused: stored as is, the whole
// value would become the user, the password empty, and the database would echo that user in
// its access denied errors (F10).
func checkCredentialSetting(name, value string) error {
	spec, ok := credentialSettings[name]
	if !ok {
		return nil
	}
	pair := value
	if spec.base64 {
		decoded, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return fmt.Errorf("%w: %s must be user:password encoded in base64", ErrInvalidCredentialFormat, name)
		}
		pair = string(decoded)
	}
	if pair == "" && spec.clearable {
		return nil
	}
	user, password, found := strings.Cut(pair, ":")
	if !found || user == "" || (password == "" && !spec.passwordOptional) {
		encoding := "in clear"
		if spec.base64 {
			encoding = "encoded in base64"
		}
		return fmt.Errorf("%w: %s must be user:password %s, with a user and a password", ErrInvalidCredentialFormat, name, encoding)
	}
	// the SSH user is refused by its setter with spaces around it: refuse it here too, so the answer is a 400
	if name == "onpremise-ssh-credential" && user != strings.TrimSpace(user) {
		return fmt.Errorf("%w: %s: the user has spaces around it", ErrInvalidCredentialFormat, name)
	}
	return nil
}

// onPremiseSSHSettings are the on-premise orchestrator's SSH settings other than its credential
// (which follows the credential chain, T16's credential exception): set in the configuration
// file under /etc, on the command line or in the environment, they are refused by the API.
var onPremiseSSHSettings = map[string]bool{
	"onpremise-ssh":                    true,
	"onpremise-ssh-port":               true,
	"onpremise-ssh-private-key":        true,
	"onpremise-ssh-start-db-script":    true,
	"onpremise-ssh-start-proxy-script": true,
	"onpremise-ssh-stop-proxy-script":  true,
	"onpremise-ssh-db-job-script":      true,
	"onpremise-ssh-upgrade-db-script":  true,
}

// immutableClusterSetting refuses a change of an on-premise SSH setting the immutable
// configuration sets (T16): the operator's, on the host, changed there.
func immutableClusterSetting(mycluster *cluster.Cluster, name string) error {
	if (onPremiseSSHSettings[name] || config.IsProvActionScriptKey(name)) && mycluster.Conf.IsVariableImmutable(name) {
		return fmt.Errorf("%s: %w", name, errImmutableGlobalSetting)
	}
	// a key the cluster's orchestrator block sets is the block's: changed in the block
	// (ORCHESTRATOR_INTERFACE.md 3.1), never per cluster
	if mycluster.Conf.OrchestratorBlockOwns(name) {
		return fmt.Errorf("%s is set by orchestrator %s: %w", name, mycluster.Conf.ProvOrchestratorName, errOrchestratorBlockSetting)
	}
	return nil
}

// errOrchestratorBlockSetting refuses (409) a cluster setting its orchestrator block sets: the
// infrastructure is the block's, the cluster only attaches it (#2657).
var errOrchestratorBlockSetting = errors.New("the orchestrator block sets it: change it in Setup → Orchestrators (the instance administrator)")

// setSettingErrorCode is the HTTP status of a refused cluster setting.
func setSettingErrorCode(err error) int {
	switch {
	case errors.Is(err, ErrInvalidCredentialFormat):
		return http.StatusBadRequest
	case errors.Is(err, cluster.ErrCredentialChangeRefused), errors.Is(err, errImmutableGlobalSetting), errors.Is(err, errOrchestratorBlockSetting), errors.Is(err, cluster.ErrOrchestratorChangeWithServices):
		return http.StatusConflict
	case err.Error() == "Setting not found":
		return http.StatusNotImplemented
	}
	return http.StatusInternalServerError
}

func (repman *ReplicationManager) setClusterSetting(mycluster *cluster.Cluster, name string, value string) error {
	if err := checkCredentialSetting(name, value); err != nil {
		return err
	}
	if err := immutableClusterSetting(mycluster, name); err != nil {
		return err
	}
	var isactive = setIsActive(value)
	var err error
	trackedSecretsBefore := mycluster.TrackedSecretCompareSnapshot()

	fmtlog, logargs := GetApiChangeLogFormat(name, value)

	//not immutable
	if !mycluster.Conf.IsVariableImmutable(name) {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", fmtlog, logargs...)
	} else {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Overwriting an immutable parameter defined in config , please use config-merge command to preserve them between restart")
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", fmtlog, logargs...)
	}
	if isProvAppTemplateRepoSetting(name) && !mycluster.Conf.ProvAppTemplateRepoAllowOverride {
		return errors.New("cluster override is disabled for prov-app-template-repo* settings")
	}
	if config.IsProvActionScriptKey(name) {
		// a pre or post script of an orchestrator action (prov-<type>-<action>-pre-script): a
		// program of the replication-manager host, base64 like every value that holds a path, an
		// executable or empty (no script). The instance admin's (ACL: global-settings)
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		_, storeValue, err := resolveExecutablePath(string(val), name)
		if err != nil {
			return err
		}
		*mycluster.Conf.ProvActionScriptField(name) = storeValue
		mycluster.ConfigManager.SaveConfig(mycluster, false)
		return nil
	}

	switch name {
	case "cloud18-external-sysops", "cloud18-external-dbops":
		// a direct assignment by the admin (#2371): empty clears it and its status, an email sets it
		// active; no workflow, no email. The ext-role workflow (#983) stays the sponsor's path.
		if err := setExternalOps(mycluster, name, value); err != nil {
			return err
		}
	case "cloud18-marketplace-gwu-free-units":
		// per-cluster override of the free GWU traffic allowance (#1872)
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || n < 0 {
			return fmt.Errorf("cloud18-marketplace-gwu-free-units must be a whole number of GWU, got %q", value)
		}
		mycluster.Conf.Cloud18MarketplaceGWUFreeUnits = n
	case "replication-credential":
		if err := mycluster.CanSetCredential(name); err != nil {
			return err
		}
		if err := mycluster.SetReplicationCredential(value); err != nil {
			return err
		}
	case "failover-max-slave-delay":
		val, _ := strconv.ParseInt(value, 10, 64)
		mycluster.SetRplMaxDelay(val)
	case "switchover-wait-route-change":
		mycluster.SetSwitchoverWaitRouteChange(value)
	case "switchover-wait-write-query":
		if err := mycluster.SetSwitchoverWaitWriteQuery(value); err != nil {
			return err
		}
	case "switchover-wait-trx":
		if err := mycluster.SetSwitchoverWaitTrx(value); err != nil {
			return err
		}
	case "failover-limit":
		val, _ := strconv.Atoi(value)
		mycluster.SetFailLimit(val)
	case "autorejoin-async-flashback-drop-binlog-max-transactions":
		val, err := strconv.Atoi(value)
		if err != nil || val < 0 {
			return fmt.Errorf("autorejoin-async-flashback-drop-binlog-max-transactions: %q is not a count of transactions", value)
		}
		mycluster.Conf.AutorejoinAsyncFlashbackDropBinlogMaxTransactions = val
	case "backup-keep-last":
		err = mycluster.SetBackupKeepLastN(value)
		if err != nil {
			return err
		}
	case "backup-snapshot-plugin":
		if _, ok := config.SnapshotPlugin(value); !ok || value == config.ConstSnapshotPluginScript {
			return fmt.Errorf("unknown snapshot plugin %q: zfs, lvm or an external plugin (the script is set by backup-snapshot-script)", value)
		}
		mycluster.Conf.BackupSnapshotPlugin = value
	case "backup-snapshot-target":
		if err := config.ValidSnapshotTarget(value); err != nil {
			return err
		}
		mycluster.Conf.BackupSnapshotTarget = value
	case "backup-snapshot-keep":
		keep, err := strconv.Atoi(value)
		if err != nil || keep < 1 || keep > config.ConstSnapshotKeepMax {
			return fmt.Errorf("backup-snapshot-keep must be 1 to %d", config.ConstSnapshotKeepMax)
		}
		mycluster.Conf.BackupSnapshotKeep = keep
	case "backup-snapshot-lvm-size":
		if err := config.ValidSnapshotLVMSize(value); err != nil {
			return err
		}
		mycluster.Conf.BackupSnapshotLVMSize = value
	case "backup-snapshot-timeout":
		timeout, err := strconv.Atoi(value)
		if err != nil || timeout < 10 {
			return errors.New("backup-snapshot-timeout must be 10 seconds or more")
		}
		mycluster.Conf.BackupSnapshotTimeout = timeout
	case "backup-snapshot-script":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		_, storeValue, err := resolveExecutablePath(string(val), "backup-snapshot-script")
		if err != nil {
			return err
		}
		mycluster.Conf.BackupSnapshotScript = storeValue
	case "backup-logical-remote-pickup-timeout":
		if err = mycluster.SetBackupLogicalRemotePickupTimeout(value); err != nil {
			return err
		}
	case "backup-logical-remote-report-timeout":
		if err = mycluster.SetBackupLogicalRemoteReportTimeout(value); err != nil {
			return err
		}
	case "backup-logical-remote-arm-timeout":
		if err = mycluster.SetBackupLogicalRemoteArmTimeout(value); err != nil {
			return err
		}
	case "sysbench-test":
		if err := mycluster.SetSysbenchTest(value); err != nil {
			return err
		}
	case "sysbench-time":
		if err := mycluster.SetSysbenchTime(value); err != nil {
			return err
		}
	case "sysbench-threads":
		if err := mycluster.SetSysbenchThreads(value); err != nil {
			return err
		}
	case "sysbench-tables":
		if err := mycluster.SetSysbenchTables(value); err != nil {
			return err
		}
	case "sysbench-scale":
		if err := mycluster.SetSysbenchScale(value); err != nil {
			return err
		}
	case "backup-keep-hourly":
		err = mycluster.SetBackupKeepHourly(value)
		if err != nil {
			return err
		}
	case "backup-keep-daily":
		err = mycluster.SetBackupKeepDaily(value)
		if err != nil {
			return err
		}
	case "backup-keep-monthly":
		err = mycluster.SetBackupKeepMonthly(value)
		if err != nil {
			return err
		}
	case "backup-keep-weekly":
		err = mycluster.SetBackupKeepWeekly(value)
		if err != nil {
			return err
		}
	case "backup-keep-yearly":
		err = mycluster.SetBackupKeepYearly(value)
		if err != nil {
			return err
		}
	case "backup-keep-within":
		err = mycluster.SetBackupKeepWithin(value)
		if err != nil {
			return err
		}
	case "backup-splitdump-file-size":
		trimmed := strings.TrimSpace(value)
		if trimmed != "" {
			if _, err := splitdump.ParseSizeBytes(trimmed); err != nil {
				return fmt.Errorf("invalid value for backup-splitdump-file-size: %q", value)
			}
		}
		mycluster.Conf.BackupSplitdumpFileSize = trimmed
	case "backup-splitdump-create-databases":
		mycluster.Conf.BackupSplitdumpCreateDatabases = applyIsActive(mycluster.Conf.BackupSplitdumpCreateDatabases, isactive)
	case "backup-restore-definer-strict":
		mycluster.Conf.BackupRestoreDefinerStrict = applyIsActive(mycluster.Conf.BackupRestoreDefinerStrict, isactive)
	case "backup-keep-within-hourly":
		err = mycluster.SetBackupKeepWithinHourly(value)
		if err != nil {
			return err
		}
	case "backup-keep-within-daily":
		err = mycluster.SetBackupKeepWithinDaily(value)
		if err != nil {
			return err
		}
	case "backup-keep-within-monthly":
		err = mycluster.SetBackupKeepWithinMonthly(value)
		if err != nil {
			return err
		}
	case "backup-keep-within-weekly":
		err = mycluster.SetBackupKeepWithinWeekly(value)
		if err != nil {
			return err
		}
	case "backup-keep-within-yearly":
		err = mycluster.SetBackupKeepWithinYearly(value)
		if err != nil {
			return err
		}
	case "backup-keep-tag-policies":
		err = mycluster.SetBackupKeepTagPolicies(value)
		if err != nil {
			return err
		}
	case "backup-disk-treshold-warn":
		val, _ := strconv.Atoi(value)
		mycluster.Conf.BackupDiskTresholdWarn = val
	case "backup-disk-treshold-crit":
		val, _ := strconv.Atoi(value)
		mycluster.Conf.BackupDiskTresholdCrit = val
	case "backup-estimate-size-percentage":
		val, _ := strconv.Atoi(value)
		mycluster.Conf.BackupEstimateSizePercentage = val
	case "backup-growth-percentage":
		val, _ := strconv.Atoi(value)
		mycluster.Conf.BackupGrowthPercentage = val
	case "compress-backups-parallel-blocks":
		val, err := strconv.Atoi(value)
		if err != nil {
			return fmt.Errorf("invalid value for compress-backups-parallel-blocks: %q", value)
		}
		if val < 1 || val > 32 {
			return fmt.Errorf("compress-backups-parallel-blocks must be between 1 and 32, got %d", val)
		}
		mycluster.Conf.CompressBackupsParallelBlocks = val
	case "compress-backups-decompress-buffer-size":
		val, err := strconv.Atoi(value)
		if err != nil {
			return fmt.Errorf("invalid value for compress-backups-decompress-buffer-size: %q", value)
		}
		if val <= 0 {
			return fmt.Errorf("compress-backups-decompress-buffer-size must be greater than 0, got %d", val)
		}
		mycluster.Conf.CompressBackupsDecompressBufferSize = val
	case "backup-reseed-remote-decompress":
		mycluster.Conf.BackupReseedRemoteDecompress = applyIsActive(mycluster.Conf.BackupReseedRemoteDecompress, isactive)
	case "onpremise-ssh":
		mycluster.Conf.OnPremiseSSH = applyIsActive(mycluster.Conf.OnPremiseSSH, isactive)
	case "proxmox-api-insecure":
		mycluster.Conf.ProxmoxAPIInsecure = applyIsActive(mycluster.Conf.ProxmoxAPIInsecure, isactive)
	case "prov-db-rolling-upgrade-host":
		mycluster.Conf.ProvDbRollingUpgradeHost = applyIsActive(mycluster.Conf.ProvDbRollingUpgradeHost, isactive)
	case "compress-backups-logical":
		normalized, err := normalizeCompressionOverride(value)
		if err != nil {
			return err
		}
		mycluster.Conf.CompressBackupsLogical = normalized
	case "compress-backups-physical":
		normalized, err := normalizeCompressionOverride(value)
		if err != nil {
			return err
		}
		mycluster.Conf.CompressBackupsPhysical = normalized
	case "compress-backups-compression-level":
		val, err := strconv.Atoi(value)
		if err != nil {
			return fmt.Errorf("invalid value for compress-backups-compression-level: %q", value)
		}
		if val < 1 || val > 9 {
			return fmt.Errorf("compress-backups-compression-level must be between 1 and 9, got %d", val)
		}
		mycluster.Conf.CompressBackupsCompressionLevel = val
	case "db-log-rotate":
		oldVal := mycluster.Conf.DBLogRotate
		newVal := applyIsActive(mycluster.Conf.DBLogRotate, isactive)
		mycluster.Conf.DBLogRotate = newVal
		if newVal != oldVal {
			// Nothing else notices this flag turning off -- close any writers
			// cached while it was on instead of leaving them open
			// indefinitely (mirrors the db-log-on-backup-storage case below).
			mycluster.CloseAllDBLogWriters()
		}
	case "db-log-on-backup-storage":
		oldVal := mycluster.Conf.DBLogOnBackupStorage
		newVal := applyIsActive(mycluster.Conf.DBLogOnBackupStorage, isactive)
		mycluster.Conf.DBLogOnBackupStorage = newVal
		if newVal != oldVal {
			// Already-running tailers keep following whatever path they were
			// opened against; restart them so they pick up the new canonical
			// location instead of silently going stale until a repman restart.
			mycluster.RestartDBLogTailers()
		}
	case "db-log-rotate-max-size":
		val, err := strconv.Atoi(value)
		if err != nil || val <= 0 {
			return fmt.Errorf("db-log-rotate-max-size must be greater than 0, got %q", value)
		}
		mycluster.Conf.DBLogRotateMaxSize = val
	case "db-log-rotate-max-backup":
		val, err := strconv.Atoi(value)
		if err != nil || val < 0 {
			return fmt.Errorf("db-log-rotate-max-backup must be greater than or equal to 0, got %q", value)
		}
		mycluster.Conf.DBLogRotateMaxBackup = val
	case "db-log-rotate-max-age":
		val, err := strconv.Atoi(value)
		if err != nil || val < 0 {
			return fmt.Errorf("db-log-rotate-max-age must be greater than or equal to 0, got %q", value)
		}
		mycluster.Conf.DBLogRotateMaxAge = val
	case "backup-restic-purge-oldest-on-disk-space":
		mycluster.Conf.BackupResticPurgeOldestOnDiskSpace = applyIsActive(mycluster.Conf.BackupResticPurgeOldestOnDiskSpace, isactive)
	case "backup-restic-allow-unsafe-mount":
		mycluster.Conf.BackupResticAllowUnsafeMount = applyIsActive(mycluster.Conf.BackupResticAllowUnsafeMount, isactive)
		if mycluster.ResticManager != nil {
			mycluster.ResticManager.AllowUnsafeMount = mycluster.Conf.BackupResticAllowUnsafeMount
		}
	case "backup-restic-mount-target-dir":
		mycluster.Conf.BackupResticMountTargetDir = strings.TrimSpace(value)
	case "backup-restic-mount-host":
		mycluster.Conf.BackupResticMountHost = strings.TrimSpace(value)
	case "backup-restic-mount-tag":
		err = mycluster.SetBackupResticMountTag(value)
		if err != nil {
			return err
		}
	case "backup-restic-mount-path":
		mycluster.Conf.BackupResticMountPath = strings.TrimSpace(value)
	case "backup-restic-mount-path-template":
		mycluster.Conf.BackupResticMountPathTemplate = strings.TrimSpace(value)
	case "backup-restic-mount-time-template":
		mycluster.Conf.BackupResticMountTimeTemplate = strings.TrimSpace(value)
	case "backup-restic-mount-allow-other":
		mycluster.Conf.BackupResticMountAllowOther = applyIsActive(mycluster.Conf.BackupResticMountAllowOther, isactive)
	case "backup-restic-mount-no-default-permissions":
		mycluster.Conf.BackupResticMountNoDefaultPermissions = applyIsActive(mycluster.Conf.BackupResticMountNoDefaultPermissions, isactive)
	case "backup-restic-mount-owner-root":
		mycluster.Conf.BackupResticMountOwnerRoot = applyIsActive(mycluster.Conf.BackupResticMountOwnerRoot, isactive)
	case "backup-restic-mount-no-lock":
		mycluster.Conf.BackupResticMountNoLock = applyIsActive(mycluster.Conf.BackupResticMountNoLock, isactive)
	case "backup-restic-mount-verbose":
		val, err := strconv.Atoi(value)
		if err != nil {
			return fmt.Errorf("invalid value for backup-restic-mount-verbose: %q", value)
		}
		if val < 0 || val > 3 {
			return fmt.Errorf("backup-restic-mount-verbose must be between 0 and 3, got %d", val)
		}
		mycluster.Conf.BackupResticMountVerbose = val
	case "backup-restic-mount-quiet":
		mycluster.Conf.BackupResticMountQuiet = applyIsActive(mycluster.Conf.BackupResticMountQuiet, isactive)
	case "backup-restic-purge-oldest-on-disk-threshold":
		val, _ := strconv.Atoi(value)
		mycluster.Conf.BackupResticPurgeOldestOnDiskThreshold = val
	case "backup-restic-tags":
		err = mycluster.SetBackupResticTags(value)
		if err != nil {
			return err
		}
	case "backup-restic-host":
		err = mycluster.SetBackupResticHost(value)
		if err != nil {
			return err
		}
	case "backup-restic-purge-group-by":
		err = mycluster.SetBackupResticPurgeGroupBy(value)
		if err != nil {
			return err
		}
	case "backup-restic-purge-keep-tag":
		err = mycluster.SetBackupResticPurgeKeepTag(value)
		if err != nil {
			return err
		}
	case "backup-restic-purge-host":
		mycluster.Conf.BackupResticPurgeHost = strings.TrimSpace(value)
	case "backup-restic-purge-tag":
		err = mycluster.SetBackupResticPurgeTag(value)
		if err != nil {
			return err
		}
	case "backup-restic-purge-path":
		if err := validateResticPurgePathList(value); err != nil {
			return err
		}
		mycluster.Conf.BackupResticPurgePath = strings.TrimSpace(value)
	case "backup-restic-purge-prune-max-unused":
		if err := validateResticSizeValue(value, "backup-restic-purge-prune-max-unused"); err != nil {
			return err
		}
		mycluster.Conf.BackupResticPurgePruneMaxUnused = strings.TrimSpace(value)
	case "backup-restic-purge-prune-max-repack-size":
		if err := validateResticSizeValue(value, "backup-restic-purge-prune-max-repack-size"); err != nil {
			return err
		}
		mycluster.Conf.BackupResticPurgePruneMaxRepackSize = strings.TrimSpace(value)
	case "backup-restic-timeout":
		val, err := strconv.Atoi(value)
		if err != nil {
			return fmt.Errorf("invalid value for backup-restic-timeout: %q", value)
		}
		mycluster.Conf.BackupResticTimeout = val
		if mycluster.ResticManager != nil {
			mycluster.ResticManager.SetOperationTimeout(mycluster.Conf.GetResticTimeout())
		}
	case "backup-restic-dump-timeout":
		val, err := strconv.Atoi(value)
		if err != nil {
			return fmt.Errorf("invalid value for backup-restic-dump-timeout: %q", value)
		}
		mycluster.Conf.BackupResticDumpTimeout = val
		if mycluster.ResticManager != nil {
			mycluster.ResticManager.SetDumpTimeout(mycluster.Conf.GetResticDumpTimeout())
		}
	case "backup-restic-dir-mode":
		val, err := strconv.Atoi(value)
		if err != nil {
			return fmt.Errorf("invalid value for backup-restic-dir-mode: %q", value)
		}
		oldValue := mycluster.Conf.BackupResticDirMode
		mycluster.Conf.BackupResticDirMode = val
		if err := mycluster.Conf.ValidateResticPermissions(); err != nil {
			mycluster.Conf.BackupResticDirMode = oldValue
			return err
		}
		if mycluster.ResticManager != nil {
			mycluster.ResticManager.SetPermissions(mycluster.Conf.GetResticDirMode(), mycluster.Conf.GetResticFileMode())
		}
	case "backup-restic-file-mode":
		val, err := strconv.Atoi(value)
		if err != nil {
			return fmt.Errorf("invalid value for backup-restic-file-mode: %q", value)
		}
		oldValue := mycluster.Conf.BackupResticFileMode
		mycluster.Conf.BackupResticFileMode = val
		if err := mycluster.Conf.ValidateResticPermissions(); err != nil {
			mycluster.Conf.BackupResticFileMode = oldValue
			return err
		}
		if mycluster.ResticManager != nil {
			mycluster.ResticManager.SetPermissions(mycluster.Conf.GetResticDirMode(), mycluster.Conf.GetResticFileMode())
		}
	case "backup-logical-type":
		mycluster.SetBackupLogicalType(value)
	case "backup-physical-type":
		mycluster.SetBackupPhysicalType(value)
	case "backup-binlog-type":
		mycluster.SetBackupBinlogType(value)
	case "backup-binlog-script":
		mycluster.SetBackupBinlogScript(value)
	case "binlog-parse-mode":
		mycluster.SetBinlogParseMode(value)
	case "db-servers-hosts":
		mycluster.SetDbServerHosts(value)
	case "db-servers-credential":
		if err := mycluster.CanSetCredential(name); err != nil {
			return err
		}
		if err := mycluster.CredentialChain().Set("db-servers-credential", value); err != nil {
			return err
		}
		mycluster.Conf.User = value
		mycluster.SetClusterMonitorCredentialsFromConfig()
		mycluster.ApplyMonitorCredential()
	case "db-servers-dns-timeout":
		val, err := strconv.Atoi(value)
		if err != nil || val < 1 || val > 300 {
			return fmt.Errorf("db-servers-dns-timeout must be between 1 and 300 seconds, got %q", value)
		}
		mycluster.Conf.DNSTimeout = val
	case "db-servers-monitor-extra-port":
		val, err := strconv.Atoi(value)
		if err != nil || val < 0 || val > 65535 {
			return fmt.Errorf("db-servers-monitor-extra-port must be a port between 1 and 65535, or 0 for the db-servers-hosts port, got %q", value)
		}
		mycluster.SetMonitorExtraPort(val)
	case "prov-app-docker-runtime":
		// scope server: reached from the global settings fan-out (setServerSetting), the
		// cluster routes hand it to the global handler, the MCP refuses it
		value = strings.TrimSpace(value)
		if err := config.ValidateAppDockerRuntime(value); err != nil {
			return err
		}
		mycluster.Conf.ProvAppDockerRuntime = value
	case "prov-app-docker-trusted":
		// the apps exempted from the sandbox: the instance admin's, never a cluster's (scope
		// server, the cluster routes hand it to the global handler, the MCP refuses it);
		// applied at the next provisioning or definition refresh of each app
		value = strings.Join(config.AppDockerTrustedIDs(value), ",")
		if err := config.ValidateAppDockerTrusted(value); err != nil {
			return err
		}
		mycluster.Conf.ProvAppDockerTrusted = value
	case "prov-service-plan":
		mycluster.SetServicePlan(value)
	case "prov-net-cni-cluster":
		mycluster.SetProvNetCniCluster(value)
	case "prov-orchestrator-cluster":
		mycluster.SetProvOrchestratorCluster(value)
	case "prov-kube-storage-class":
		mycluster.SetProvKubeStorageClass(value)
	case "prov-kube-proxy-storage-class":
		mycluster.SetProvKubeProxyStorageClass(value)
	case "prov-kube-pvc-layout":
		if err := mycluster.SetProvKubePVCLayout(value); err != nil {
			return err
		}
	case "prov-db-disk-size":
		mycluster.SetDBDiskSize(value)
	case "prov-db-cpu-cores":
		mycluster.SetDBCores(value)
	case "prov-db-memory":
		mycluster.SetDBMemorySize(value)
	case "prov-app-dynamic-resource":
		if isactive == nil {
			return fmt.Errorf("prov-app-dynamic-resource must be true or false")
		}
		mycluster.Conf.ProvAppDynamicResource = *isactive
	case "app-config-in-section":
		if isactive == nil {
			return fmt.Errorf("app-config-in-section must be true or false")
		}
		mycluster.Conf.AppConfigInSection = *isactive
	case "prov-db-dynamic-resource":
		if isactive == nil {
			return fmt.Errorf("prov-db-dynamic-resource must be true or false")
		}
		if err := mycluster.SetProvDBDynamicResource(*isactive); err != nil {
			return err
		}
	case "prov-db-memory-shared-pct":
		mycluster.Conf.ProvMemSharedPct = value
	case "prov-db-memory-threaded-pct":
		mycluster.Conf.ProvMemThreadedPct = value
	case "prov-db-columnstore-block-cache-mb":
		mb, err := strconv.Atoi(value)
		if err != nil || mb < 0 {
			return fmt.Errorf("prov-db-columnstore-block-cache-mb must be a number of MB, 0 for a third of the columnstore share")
		}
		mycluster.Conf.ProvDbColumnstoreBlockCacheMb = mb
	case "prov-db-columnstore-um-mem-mb":
		mb, err := strconv.Atoi(value)
		if err != nil || mb < 0 {
			return fmt.Errorf("prov-db-columnstore-um-mem-mb must be a number of MB, 0 for two thirds of the columnstore share")
		}
		mycluster.Conf.ProvDbColumnstoreUmMemMb = mb
	case "prov-db-disk-iops":
		mycluster.SetDBDiskIOPS(value)
	case "prov-db-max-connections":
		mycluster.SetDBMaxConnections(value)
	case "prov-db-expire-log-days":
		mycluster.SetDBExpireLogDays(value)
	case "prov-db-binlog-total-size-pct":
		mycluster.SetDBBinlogTotalSizePct(value)
	case "prov-db-replication-parallel-threads":
		mycluster.SetDBReplicationParallelThreads(value)
	case "prov-db-replication-domain-parallel-threads":
		mycluster.SetDBReplicationDomainParallelThreads(value)
	case "prov-db-agents":
		mycluster.SetProvDbAgents(value)
	case "prov-proxy-agents":
		mycluster.SetProvProxyAgents(value)
	case "prov-orchestrator":
		err = mycluster.SetProvOrchestrator(value)
	case "prov-sphinx-img":
		mycluster.SetProvSphinxImage(value)
	case "prov-sphinx-index-name":
		err = mycluster.SetProvSphinxIndexName(value)
	case "prov-sphinx-index-query":
		err = mycluster.SetProvSphinxIndexQuery(value)
	case "prov-db-image":
		err = mycluster.SetProvDBImage(value)
	case "prov-db-docker-xtrabackup-img":
		if err := mycluster.SetProvDbDockerXtrabackupImg(value); err != nil {
			return err
		}
	case "prov-db-run-as-uid":
		if err := mycluster.SetProvDBRunAsUID(value); err != nil {
			return err
		}
	case "prov-db-volume-uid":
		if err := mycluster.SetProvDBVolumeUID(value); err != nil {
			return err
		}
	case "prov-db-disk-type":
		mycluster.SetProvDbDiskType(value)
	case "prov-db-disk-fs":
		mycluster.SetProvDbDiskFS(value)
	case "prov-db-disk-pool":
		mycluster.SetProvDbDiskPool(value)
	case "prov-db-volume-data":
		mycluster.SetProvDbVolumeData(value)
	case "proxmox-api-url", "prov-db-host-vmids", "prov-db-host-template", "prov-proxy-host-template", "prov-db-host-image-url", "prov-db-host-image-checksum", "prov-db-host-upgrade-script":
		// base64 like every value that may hold a slash (a URL, node/vmid, a path)
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		if err := mycluster.SetProxmoxSetting(name, string(val)); err != nil {
			return err
		}
	case "proxmox-api-token":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		if err := mycluster.SetProxmoxAPIToken(string(val)); err != nil {
			return err
		}
	case "onpremise-ssh-credential":
		// user:password in base64, checked above; the password may be empty (the private key)
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		if err := mycluster.SetOnPremiseSSHCredential(string(val)); err != nil {
			return err
		}
	case "onpremise-ssh-private-key":
		// base64 of a path on the replication-manager host, or of the key itself
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		if err := mycluster.SetOnPremiseSSHPrivateKey(string(val)); err != nil {
			return err
		}
	case "onpremise-ssh-start-db-script", "onpremise-ssh-start-proxy-script", "onpremise-ssh-stop-proxy-script", "onpremise-ssh-db-job-script", "onpremise-ssh-upgrade-db-script":
		// base64 like every value that holds a path
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		if err := mycluster.SetOnPremiseSSHSetting(name, string(val)); err != nil {
			return err
		}
	case "onpremise-ssh-port":
		if err := mycluster.SetOnPremiseSSHSetting(name, value); err != nil {
			return err
		}
	case "prov-db-host-reboot-timeout":
		if err := mycluster.SetProvDbHostRebootTimeout(value); err != nil {
			return err
		}
	case "prov-db-start-timeout":
		if err := mycluster.SetProvDbStartTimeout(value); err != nil {
			return err
		}
	case "prov-proxy-start-timeout":
		if err := mycluster.SetProvProxyStartTimeout(value); err != nil {
			return err
		}
	case "prov-db-disk-device":
		mycluster.SetProvDbDiskDevice(value)
	case "prov-db-service-type":
		mycluster.SetProvDbServiceType(value)
	case "prov-db-resource-align":
		mycluster.Conf.ProvDBResourceAlign = value
	case "prov-db-dynamic-resize-policy":
		mycluster.Conf.ProvDBDynamicResizePolicy = value
	case "prov-db-dynamic-resize-daily-time":
		mycluster.Conf.ProvDBDynamicResizeDailyTime = value
	case "prov-db-cap-safety-pct":
		mycluster.Conf.ProvDBCapSafetyPct, _ = strconv.Atoi(value)
	case "prov-db-cap-shrink-pct":
		mycluster.Conf.ProvDBCapShrinkPct, _ = strconv.Atoi(value)
	case "prov-db-overcommit-pct":
		mycluster.Conf.ProvDBOvercommitPct, _ = strconv.Atoi(value)
	case "prov-db-undercommit-pct":
		mycluster.Conf.ProvDBUndercommitPct, _ = strconv.Atoi(value)
	case "prov-db-scale-up-config-in-plan-speed":
		mycluster.Conf.ScaleUpConfigInPlanSpeed = value
	case "prov-db-scale-down-config-in-plan-speed":
		mycluster.Conf.ScaleDownConfigInPlanSpeed = value
	case "prov-db-scale-up-plan-speed":
		mycluster.Conf.ScaleUpPlanSpeed = value
	case "prov-db-scale-down-plan-speed":
		mycluster.Conf.ScaleDownPlanSpeed = value
	case "proxysql-servers-credential":
		if err := mycluster.SetProxyServersCredential(value, config.ConstProxySqlproxy); err != nil {
			return err
		}
	case "proxy-servers-backend-max-connections":
		mycluster.SetProxyServersBackendMaxConnections(value)
	case "proxy-servers-backend-max-replication-lag":
		mycluster.SetProxyServersBackendMaxReplicationLag(value)
	case "maxscale-servers-credential":
		if err := mycluster.SetProxyServersCredential(value, config.ConstProxyMaxscale); err != nil {
			return err
		}
	case "shardproxy-servers-credential":
		if err := mycluster.SetProxyServersCredential(value, config.ConstProxySpider); err != nil {
			return err
		}
	case "prov-proxy-disk-size":
		mycluster.SetProxyDiskSize(value)
	case "prov-proxy-cpu-cores":
		mycluster.SetProxyCores(value)
	case "prov-proxy-memory":
		mycluster.SetProxyMemorySize(value)
	case "prov-proxy-docker-proxysql-img":
		mycluster.SetProvProxySQLImage(value)
	case "prov-proxy-docker-maxscale-img":
		mycluster.SetProvMaxscaleImage(value)
	case "prov-proxy-docker-haproxy-img":
		mycluster.SetProvHaproxyImage(value)
	case "prov-proxy-docker-shardproxy-img":
		mycluster.SetProvShardproxyImage(value)
	case "prov-proxy-disk-type":
		mycluster.SetProvProxyDiskType(value)
	case "prov-proxy-disk-fs":
		mycluster.SetProvProxyDiskFS(value)
	case "prov-proxy-disk-pool":
		mycluster.SetProvProxyDiskPool(value)
	case "prov-proxy-disk-device":
		mycluster.SetProvProxyDiskDevice(value)
	case "prov-proxy-service-type":
		mycluster.SetProvProxyServiceType(value)
	case "monitoring-address":
		mycluster.SetMonitoringAddress(value)
	case "scheduler-db-servers-logical-backup-cron":
		mycluster.SetSchedulerDbServersLogicalBackupCron(value)
	case "backup-streaming-provider":
		if err := mycluster.SetBackupStreamingProvider(value); err != nil {
			return err
		}
	case "backup-streaming-bucket":
		mycluster.SetBackupStreamingBucket(value)
	case "prov-db-http-proxy":
		if err := mycluster.SetProvDBHttpProxy(value); err != nil {
			return err
		}
	case "prov-db-no-proxy":
		if err := mycluster.SetProvDBNoProxy(value); err != nil {
			return err
		}
	case "prov-db-s3-provider":
		if err := mycluster.SetProvDbS3Provider(value); err != nil {
			return err
		}
	case "scheduler-archive-purge-cron":
		mycluster.SetSchedulerArchivePurgeCron(value)
	case "backup-archive-purge-trigger":
		if err := mycluster.SetArchivePurgeTrigger(value); err != nil {
			return err
		}
	case "scheduler-db-servers-logs-cron":
		mycluster.SetSchedulerDbServersLogsCron(value)
	case "scheduler-db-servers-logs-table-rotate-cron":
		mycluster.SetSchedulerDbServersLogsTableRotateCron(value)
	case "scheduler-db-servers-optimize-cron":
		mycluster.SetSchedulerDbServersOptimizeCron(value)
	case "scheduler-db-servers-analyze-cron":
		mycluster.SetSchedulerDbServersAnalyzeCron(value)
	case "scheduler-db-servers-physical-backup-cron":
		mycluster.SetSchedulerDbServersPhysicalBackupCron(value)
	case "scheduler-rolling-reprov-cron":
		mycluster.SetSchedulerRollingReprovCron(value)
	case "scheduler-rolling-restart-cron":
		mycluster.SetSchedulerRollingRestartCron(value)
	case "scheduler-sla-rotate-cron":
		mycluster.SetSchedulerSlaRotateCron(value)
	case "scheduler-jobs-ssh-cron":
		mycluster.SetSchedulerJobsSshCron(value)
	case "scheduler-jobs-mode":
		mycluster.Conf.SchedulerJobsMode = value
	case "scheduler-jobs-exec-remote":
		mycluster.Conf.SchedulerJobsExecRemote = value
		mycluster.Conf.ParseJobsExecOverrides()
	case "scheduler-alert-disable-cron":
		mycluster.SetSchedulerAlertDisableCron(value)
	case "scheduler-rotate-passwords-cron":
		if err := mycluster.SetSchedulerRotatePasswordsCron(value); err != nil {
			return err
		}
	case "monitoring-schema-scheduler-cron":
		mycluster.SetMonitoringSchemaSchedulerCron(value)
	case "monitoring-checksum-scheduler-cron":
		mycluster.SetMonitoringChecksumSchedulerCron(value)
	case "monitoring-schema-ignore-tables":
		mycluster.SetMonitoringSchemaIgnoreTables(value)
	case "monitoring-schema-events-page-size":
		val, err := strconv.Atoi(value)
		if err != nil || val < 1 || val > dbhelper.MaxEventChecksumPageSize {
			return fmt.Errorf("invalid value for %s: %q, expected an integer from 1 to %d", name, value, dbhelper.MaxEventChecksumPageSize)
		}
		mycluster.Conf.MonitorSchemaEventsPageSize = val
	case "monitoring-schema-events-max":
		val, err := strconv.Atoi(value)
		if err != nil || val < 1 || val > dbhelper.MaxEventChecksumMaxEvents {
			return fmt.Errorf("invalid value for %s: %q, expected an integer from 1 to %d", name, value, dbhelper.MaxEventChecksumMaxEvents)
		}
		mycluster.Conf.MonitorSchemaEventsMax = val
	case "backup-binlogs-keep":
		mycluster.SetBackupBinlogsKeep(value)
	case "replication-plugin-destination":
		if err := mycluster.SetReplicationPluginDestination(value); err != nil {
			return err
		}
	case "replication-plugin-tables":
		mycluster.Conf.ReplicationPluginTables = strings.TrimSpace(value)
	case "replication-plugin-feed-source-cluster":
		v := strings.TrimSpace(value)
		if v != "" && v == mycluster.Name {
			// a feed from the cluster into itself would apply its own changes again, without end
			return fmt.Errorf("invalid value for %s: %q is this cluster, a feed reads another cluster", name, v)
		}
		former := mycluster.Conf.ReplicationPluginFeedSourceCluster
		mycluster.Conf.ReplicationPluginFeedSourceCluster = v
		if former != v {
			// the shared DDL capture of the former and the new source, as their consumers want it now
			go mycluster.ReconcileFeedSourceDDLCapture(former)
		}
	case "replication-plugin-feed-database":
		mycluster.Conf.ReplicationPluginFeedDatabase = strings.TrimSpace(value)
	case "replication-plugin-feed-schema-map":
		if _, err := wire.ParseSchemaMap(value); err != nil {
			return fmt.Errorf("invalid value for %s: %w", name, err)
		}
		mycluster.Conf.ReplicationPluginFeedSchemaMap = strings.TrimSpace(value)
	case "replication-plugin-feed-tables":
		mycluster.Conf.ReplicationPluginFeedTables = strings.TrimSpace(value)
	case "replication-plugin-publish-tables":
		if err := cluster.CheckReplicationTablePatterns(value); err != nil {
			return fmt.Errorf("invalid value for %s: %w", name, err)
		}
		mycluster.Conf.ReplicationPluginPublishTables = strings.TrimSpace(value)
	case "replication-plugin-publish-s3-provider", "replication-plugin-feed-s3-provider":
		if err := mycluster.SetReplicationStreamS3Provider(name, value); err != nil {
			return err
		}
	case "replication-plugin-s3files-s3-provider":
		if err := mycluster.SetReplicationS3FilesProvider(value); err != nil {
			return err
		}
	case "replication-plugin-s3files-bucket":
		mycluster.Conf.ReplicationPluginS3FilesBucket = strings.Trim(strings.TrimSpace(value), "/")
	case "replication-plugin-s3files-prefix":
		mycluster.Conf.ReplicationPluginS3FilesPrefix = strings.Trim(strings.TrimSpace(value), "/")
	case "replication-plugin-publish-s3-bucket":
		mycluster.Conf.ReplicationPluginPublishS3Bucket = strings.Trim(strings.TrimSpace(value), "/")
	case "replication-plugin-feed-s3-bucket":
		mycluster.Conf.ReplicationPluginFeedS3Bucket = strings.Trim(strings.TrimSpace(value), "/")
	case "replication-plugin-feed-s3-source-uri", "replication-plugin-feed-s3-source-cluster", "replication-plugin-feed-s3-plugin":
		v := strings.TrimSpace(value)
		if err := cluster.CheckReplicationStreamName(v); err != nil {
			return fmt.Errorf("invalid value for %s: %w", name, err)
		}
		switch name {
		case "replication-plugin-feed-s3-source-uri":
			mycluster.Conf.ReplicationPluginFeedS3SourceUri = v
		case "replication-plugin-feed-s3-source-cluster":
			mycluster.Conf.ReplicationPluginFeedS3SourceCluster = v
		default:
			mycluster.Conf.ReplicationPluginFeedS3Plugin = v
		}
	case "replication-plugin-publish-cloud18-user", "replication-plugin-feed-cloud18-user":
		// recorded when a Cloud18 user starts the link (recordReplStreamAccount), never chosen:
		// only cleared, to let another account start it (its folder changes)
		if strings.TrimSpace(value) != "" {
			return fmt.Errorf("%s is the account the link runs as, recorded when a Cloud18 user starts it: it can only be cleared", name)
		}
		if name == "replication-plugin-publish-cloud18-user" {
			mycluster.Conf.ReplicationPluginPublishCloud18User, mycluster.Conf.ReplicationPluginPublishStartedBy = "", ""
		} else {
			mycluster.Conf.ReplicationPluginFeedCloud18User, mycluster.Conf.ReplicationPluginFeedStartedBy = "", ""
		}
	case "replication-plugin-publish-cloud18-password":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		if err := mycluster.SetCredential(name, string(val)); err != nil {
			return err
		}
		mycluster.Conf.ReplicationPluginPublishCloud18Password = string(val)
	case "replication-plugin-feed-cloud18-password":
		// base64 in the URL as every secret setting; kept encrypted in the credential store (F9), never logged (F10)
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		if err := mycluster.SetCredential(name, string(val)); err != nil {
			return err
		}
		mycluster.Conf.ReplicationPluginFeedCloud18Password = string(val)
	case "replication-plugin-feed-retained-max":
		val, err := strconv.Atoi(value)
		if err != nil || val < 1 {
			return fmt.Errorf("invalid value for %s: %q, expected a number of MB, 1 or more", name, value)
		}
		mycluster.Conf.ReplicationPluginFeedRetainedMax = val
	case "replication-plugin-source":
		v := strings.TrimSpace(value)
		if v == "" {
			v = "master"
		}
		mycluster.Conf.ReplicationPluginSource = v
	case "replication-plugin-threads":
		val, err := strconv.Atoi(value)
		if err != nil || val < 1 || val > 64 {
			return fmt.Errorf("invalid value for %s: %q, expected 1 to 64 workers", name, value)
		}
		if err := mycluster.SetReplicationPluginThreads(val); err != nil {
			return err
		}
	case "replication-plugin-restore-batch-gb":
		val, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil || val < 0.01 || val > 4 {
			return fmt.Errorf("invalid value for %s: %q, expected a size in GB from 0.01 to 4", name, value)
		}
		if err := mycluster.SetReplicationPluginRestoreBatchGB(val); err != nil {
			return err
		}
	case "replication-plugin-init-writer-memory-mb":
		val, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || val < 0 || val > 1048576 {
			return fmt.Errorf("invalid value for %s: %q, expected 0 (an eighth of prov-db-memory) to 1048576 MB", name, value)
		}
		if err := mycluster.SetReplicationPluginInitWriterMemoryMB(val); err != nil {
			return err
		}
	case "replication-plugin-sort-key-memory-mb":
		val, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || val < 0 || val > 65536 {
			return fmt.Errorf("invalid value for %s: %q, expected 0 (256) to 65536 MB", name, value)
		}
		if err := mycluster.SetReplicationPluginSortKeyMemoryMB(val); err != nil {
			return err
		}
	case "replication-plugin-rocksdb-commit-rows":
		val, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || val < 0 || val > 10000000 {
			return fmt.Errorf("invalid value for %s: %q, expected 0 (one transaction per part) to 10000000 rows", name, value)
		}
		if err := mycluster.SetReplicationPluginRocksdbCommitRows(val); err != nil {
			return err
		}
	case "replication-plugin-max-pending-mb":
		val, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || val < 0 || (val > 0 && val < 64) || val > 1048576 {
			return fmt.Errorf("invalid value for %s: %q, expected 0 (max(1024, threads x 512)) or 64 to 1048576 MB", name, value)
		}
		if err := mycluster.SetReplicationPluginMaxPendingMB(val); err != nil {
			return err
		}
	case "replication-plugin-spool-max-gb":
		val, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil || val < 0 || val > 100000 {
			return fmt.Errorf("invalid value for %s: %q, expected a size in GB, 0 to read one source session by ranges", name, value)
		}
		if err := mycluster.SetReplicationPluginSpoolMaxGB(val); err != nil {
			return err
		}
	case "replication-plugin-pack-threads":
		val, err := strconv.Atoi(value)
		if err != nil || val < 0 || val > 64 {
			return fmt.Errorf("invalid value for %s: %q, expected 0 (replication-plugin-threads) to 64 partitions at once", name, value)
		}
		if err := mycluster.SetReplicationPluginPackThreads(val); err != nil {
			return err
		}
	case "replication-plugin-rebuild-threads":
		val, err := strconv.Atoi(value)
		if err != nil || val < 1 || val > 64 {
			return fmt.Errorf("invalid value for %s: %q, expected 1 to 64 partitions at once", name, value)
		}
		if err := mycluster.SetReplicationPluginRebuildThreads(val); err != nil {
			return err
		}
	case "replication-plugin-manticore-rt-mem-limit":
		val, err := strconv.Atoi(value)
		if err != nil || val < 0 || val > 65536 {
			return fmt.Errorf("invalid value for %s: %q, expected 0 (the default) to 65536 MB", name, value)
		}
		if err := mycluster.SetReplicationPluginStatementTimeouts(name, val); err != nil {
			return err
		}
	case "replication-plugin-ddl-timeout", "replication-plugin-switch-timeout":
		val, err := strconv.Atoi(value)
		if err != nil || val < 0 || val > 86400 {
			return fmt.Errorf("invalid value for %s: %q, expected a number of seconds, 0 (the default) to 86400", name, value)
		}
		if err := mycluster.SetReplicationPluginStatementTimeouts(name, val); err != nil {
			return err
		}
	case "replication-plugin-subscriber-timeout", "replication-plugin-stall-timeout":
		val, err := strconv.Atoi(value)
		if err != nil || val < 0 {
			return fmt.Errorf("invalid value for %s: %q, expected a number of seconds, 0 (never) or more", name, value)
		}
		if name == "replication-plugin-stall-timeout" {
			mycluster.Conf.ReplicationPluginStallTimeout = val
		} else {
			mycluster.Conf.ReplicationPluginSubscriberTimeout = val
		}
	case "replication-plugin-checkpoint-interval", "replication-plugin-merge-interval", "replication-plugin-merge-interval-max":
		val, err := strconv.Atoi(value)
		if err != nil || val < 0 {
			return fmt.Errorf("invalid value for %s: %q, expected a number of seconds, 0 or more", name, value)
		}
		checkpoint, merge, mergeMax := mycluster.Conf.ReplicationPluginCheckpointInterval, mycluster.Conf.ReplicationPluginMergeInterval, mycluster.Conf.ReplicationPluginMergeIntervalMax
		switch name {
		case "replication-plugin-checkpoint-interval":
			if val == 0 {
				return fmt.Errorf("invalid value for %s: a checkpoint lasts 1 second or more", name)
			}
			checkpoint = val
		case "replication-plugin-merge-interval":
			merge = val
		default:
			// 0: the default maximum (3600 s); equal to the merge interval: the self-tuning off
			mergeMax = val
		}
		if err := mycluster.SetReplicationPluginIntervals(checkpoint, merge, mergeMax); err != nil {
			return err
		}
	case "delay-stat-rotate":
		mycluster.SetDelayStatRotate(value)
	case "print-delay-stat-interval":
		mycluster.SetPrintDelayStatInterval(value)
	case "log-level":
		val, _ := strconv.Atoi(value)
		mycluster.SetLogLevel(val)
	case "log-writer-election-level", "log-level-writer-election":
		val, _ := strconv.Atoi(value)
		mycluster.SetLogWriterElectionLevel(val)
	case "log-sst-level", "log-level-sst":
		val, _ := strconv.Atoi(value)
		mycluster.SetLogSSTLevel(val)
	case "log-heartbeat-level", "log-level-heartbeat":
		val, _ := strconv.Atoi(value)
		mycluster.SetLogHeartbeatLevel(val)
	case "log-arbitration-level", "log-level-arbitration":
		val, _ := strconv.Atoi(value)
		mycluster.Conf.LogArbitrationLevel = val
	case "log-sql-level", "log-level-sql":
		val, _ := strconv.Atoi(value)
		mycluster.SetLogSQLLevel(val)
	case "log-config-load-level", "log-level-config-load":
		val, _ := strconv.Atoi(value)
		mycluster.SetLogConfigLoadLevel(val)
	case "log-git-level", "log-level-git":
		val, _ := strconv.Atoi(value)
		mycluster.Conf.SetLogGitLevel(val)
	case "log-support-level", "log-level-support":
		val, _ := strconv.Atoi(value)
		mycluster.Conf.SetLogSupportLevel(val)
	case "log-backup-stream-level", "log-level-backup-stream":
		val, _ := strconv.Atoi(value)
		mycluster.SetLogBackupStreamLevel(val)
	case "log-orchestrator-level", "log-level-orchestrator":
		val, _ := strconv.Atoi(value)
		mycluster.SetLogOrchestratorLevel(val)
	case "log-vault-level", "log-level-vault":
		val, _ := strconv.Atoi(value)
		mycluster.SetLogVaultLevel(val)
	case "log-topology-level", "log-level-topology":
		val, _ := strconv.Atoi(value)
		mycluster.SetLogTopologyLevel(val)
	case "log-proxy-level", "log-level-proxy":
		val, _ := strconv.Atoi(value)
		mycluster.SetLogProxyLevel(val)
	case "proxysql-log-level", "log-level-proxysql":
		val, _ := strconv.Atoi(value)
		mycluster.SetProxysqlLogLevel(val)
	case "haproxy-log-level", "log-level-haproxy":
		val, _ := strconv.Atoi(value)
		mycluster.SetHaproxyLogLevel(val)
	case "proxyjanitor-log-level", "log-level-proxyjanitor":
		val, _ := strconv.Atoi(value)
		mycluster.SetProxyJanitorLogLevel(val)
	case "maxscale-log-level", "log-level-maxscale":
		val, _ := strconv.Atoi(value)
		mycluster.SetMxsLogLevel(val)
	case "force-binlog-purge-total-size":
		val, _ := strconv.Atoi(value)
		mycluster.SetForceBinlogPurgeTotalSize(val)
	case "force-binlog-purge-min-replica":
		val, _ := strconv.Atoi(value)
		mycluster.SetForceBinlogPurgeMinReplica(val)
	case "log-graphite-level", "log-level-graphite":
		val, _ := strconv.Atoi(value)
		mycluster.SetLogGraphiteLevel(val)
	case "log-binlog-purge-level", "log-level-binlog-purge":
		val, _ := strconv.Atoi(value)
		mycluster.SetLogBinlogPurgeLevel(val)
	case "log-archive-level", "log-level-restic":
		val, _ := strconv.Atoi(value)
		mycluster.SetLogResticLevel(val)
	case "log-mailer-level", "log-level-mailer":
		val, _ := strconv.Atoi(value)
		mycluster.SetLogMailerLevel(val)
	case "graphite-whitelist-template":
		mycluster.SetGraphiteWhitelistTemplate(value)
	case "graphite-metrics-queue-limit":
		val, _ := strconv.Atoi(value)
		mycluster.Conf.GraphiteMetricsQueueLimit = val
	// the vault entries' queue and timeouts (#2227): <= 0 falls back to the defaults
	case "secret-kv-queue-limit":
		val, _ := strconv.Atoi(value)
		mycluster.Conf.SecretKvQueueLimit = val
	case "secret-kv-write-timeout":
		val, _ := strconv.Atoi(value)
		mycluster.Conf.SecretKvWriteTimeout = val
	case "secret-kv-retry-interval":
		val, _ := strconv.Atoi(value)
		mycluster.Conf.SecretKvRetryInterval = val
	case "secret-kv-start-timeout":
		val, _ := strconv.Atoi(value)
		mycluster.Conf.SecretKvStartTimeout = val
	case "topology-target":
		mycluster.BootstrapTopology(value)
	case "log-task-level", "log-level-task":
		val, _ := strconv.Atoi(value)
		mycluster.SetLogTaskLevel(val)
	case "log-optimize-level", "log-level-database-optimize":
		val, _ := strconv.Atoi(value)
		mycluster.SetLogLevelDatabaseOptimize(val)
	case "log-external-script-level", "log-level-external-script":
		val, _ := strconv.Atoi(value)
		mycluster.SetLogExternalScriptLevel(val)
	case "log-stats-level", "log-level-stats":
		val, _ := strconv.Atoi(value)
		mycluster.Conf.LogStatsLevel = val
	case "log-fetch-errorlog-level", "log-level-database-errors":
		val, _ := strconv.Atoi(value)
		mycluster.SetLogLevelDatabaseErrors(val)
	case "log-fetch-sqlerrorlog-level", "log-level-database-sql-errors":
		val, _ := strconv.Atoi(value)
		mycluster.SetLogLevelDatabaseSqlErrors(val)
	case "log-fetch-slowquery-level", "log-level-database-slowquery":
		val, _ := strconv.Atoi(value)
		mycluster.SetLogLevelDatabaseSlowquery(val)
	case "log-fetch-auditlog-level", "log-level-database-audit":
		val, _ := strconv.Atoi(value)
		mycluster.SetLogLevelDatabaseAudit(val)
	case "monitoring-ignore-errors":
		mycluster.SetMonitorIgnoreErrors(value)
	case "monitoring-capture-trigger":
		mycluster.SetMonitorCaptureTrigger(value)
	case "monitoring-variable-change-script":
		mycluster.Conf.MonitorVariableChangeScript = value
	case "monitoring-variable-change-ignore":
		mycluster.Conf.MonitorVariableChangeIgnore = value
	case "monitoring-schema-change-script":
		mycluster.Conf.MonitorSchemaChangeScript = value
	case "monitoring-add-monitor-script":
		// The GUI clears a text setting with "{undefined}": an empty script, never a
		// path named "{undefined}" that would veto every add.
		if value == "{undefined}" {
			value = ""
		}
		mycluster.Conf.MonitoringAddMonitorScript = strings.TrimSpace(value)
	case "monitoring-drop-monitor-script":
		if value == "{undefined}" {
			value = ""
		}
		mycluster.Conf.MonitoringDropMonitorScript = strings.TrimSpace(value)
	case "api-token-timeout":
		val, _ := strconv.Atoi(value)
		mycluster.Conf.SetApiTokenTimeout(val)
	case "sst-send-buffer":
		val, _ := strconv.Atoi(value)
		mycluster.SetSSTBufferSize(val)
	case "alert-pushover-app-token":
		mycluster.SetAlertPushoverAppToken(value)
	case "alert-pushover-user-token":
		mycluster.SetAlertPushoverUserToken(value)
	case "alert-script":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		mycluster.SetAlertScript(string(val))
	case "alert-slack-channel":
		mycluster.SetAlertSlackChannel(value)
	case "alert-slack-url":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		mycluster.SetAlertSlackUrl(string(val))
	case "alert-slack-user":
		mycluster.SetAlertSlackUser(value)
	case "cloud18-alert":
		oldValue := mycluster.Conf.Cloud18Alert
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			mycluster.Conf.Cloud18Alert = newValue
			if mycluster.Conf.Cloud18Alert {
				mycluster.LogSlack.Activate("cloud18", true)
			} else {
				mycluster.LogSlack.Deactivate("cloud18", true)
			}
		}
	case "cloud18-alert-slack-channel":
		mycluster.SetCloud18AlertSlackChannel(value)
	case "cloud18-alert-slack-url":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		mycluster.SetCloud18AlertSlackUrl(string(val))
	case "cloud18-alert-slack-user":
		mycluster.SetCloud18AlertSlackUser(value)
	case "alert-teams-proxy-url":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		mycluster.SetAlertTeamsProxyUrl(string(val))
	case "alert-teams-state":
		mycluster.SetAlertTeamsState(value)
	case "alert-teams-url":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		mycluster.SetAlertTeamsUrl(string(val))
	case "monitoring-alert-trigger":
		mycluster.SetMonitoringAlertTriggerl(value)
	case "alert-queue-limit", "alert-send-timeout", "alert-script-timeout", "alert-alertmanager-timeout", "alert-alertmanager-resend-interval", "alert-telegram-timeout":
		if err := mycluster.SetAlertChannelInt(name, value); err != nil {
			return err
		}
	case "alert-alertmanager-user", "alert-telegram-chat-id", "alert-telegram-parse-mode":
		if err := mycluster.SetAlertChannelSetting(name, value); err != nil {
			return err
		}
	case "alert-alertmanager-url", "alert-telegram-api-url":
		// base64 like every value that may hold a slash
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		if err := mycluster.SetAlertChannelSetting(name, string(val)); err != nil {
			return err
		}
	case "alert-alertmanager-password", "alert-alertmanager-bearer-token", "alert-telegram-bot-token":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		if err := mycluster.SetAlertChannelSecret(name, string(val)); err != nil {
			return err
		}
	case "mail-smtp-addr":
		mycluster.Conf.SetMailSmtpAddr(value)
	case "mail-smtp-password":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		if err := mycluster.SetCredential("mail-smtp-password", string(val)); err != nil {
			return err
		}
		mycluster.Conf.MailSMTPPassword = string(val)
		mycluster.Mailer.UpdateAuth(mycluster.Conf.MailSMTPUser, mycluster.Conf.MailSMTPPassword)
	case "mail-smtp-user":
		mycluster.Conf.SetMailSmtpUser(value)
		mycluster.Mailer.UpdateAuth(value, mycluster.Conf.GetDecryptedValue("mail-smtp-password"))
	case "mail-to":
		mycluster.Conf.SetMailTo(value)
	case "mail-from":
		mycluster.Conf.SetMailFrom(value)
		mycluster.Mailer.SetFrom(value)
	case "scheduler-alert-disable-time":
		val, _ := strconv.Atoi(value)
		mycluster.SetSchedulerAlertDisableTime(val)
	case "cloud18":
		mycluster.Conf.Cloud18 = (value == "true")
		if mycluster.Conf.Cloud18 && mycluster.Conf.Cloud18Alert {
			mycluster.LogSlack.Activate("cloud18", true)
		} else {
			mycluster.LogSlack.Deactivate("cloud18", true)
		}
	case "cloud18-domain":
		mycluster.Conf.Cloud18Domain = value
	case "cloud18-sub-domain":
		mycluster.Conf.Cloud18SubDomain = value
	case "cloud18-sub-domain-zone":
		mycluster.Conf.Cloud18SubDomainZone = value
	case "cloud18-gitlab-user":
		mycluster.Conf.Cloud18GitUser = value
	case "cloud18-gitlab-password":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		if err := mycluster.SetCredential("cloud18-gitlab-password", string(val)); err != nil {
			return err
		}
		mycluster.Conf.Cloud18GitPassword = string(val)
	case "cloud18-domain-secret":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		if err := mycluster.SetCredential("cloud18-domain-secret", string(val)); err != nil {
			return err
		}
		mycluster.Conf.Cloud18DomainSecret = string(val)
	case "cloud18-identity-url":
		mycluster.Conf.Cloud18IdentityURL = value
	case "cloud18-platform-description":
		mycluster.Conf.Cloud18PlatformDescription = value
	case "cloud18-archive-offer-requests":
		if err := validArchiveOfferRequests(value); err != nil {
			return err
		}
		mycluster.Conf.Cloud18ArchiveOfferRequests = normalizedArchiveOfferRequests(value)
	case "log-level-file":
		val, _ := strconv.Atoi(value)
		mycluster.Conf.LogFileLevel = val
	case "backup-archive-mode":
		if err := mycluster.SetBackupArchiveMode(value); err != nil {
			return err
		}
	case "backup-archive-name":
		if err := mycluster.SetBackupArchiveName(value); err != nil {
			return err
		}
	case "backup-restic-local-repository":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		repoPath := strings.TrimSpace(string(val))
		if mycluster.Conf.BackupArchiveMode == config.ConstBackupArchiveModeResticSftp {
			if err := cluster.ValidateResticSftpRepository(repoPath); err != nil {
				return err
			}
		}
		mycluster.Conf.BackupResticLocalRepository = repoPath
		if err := mycluster.ReloadResticEnv(); err != nil {
			return err
		}
	case "backup-restic-repository":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		mycluster.Conf.BackupResticRepository = string(val)
		if err := mycluster.ReloadResticEnv(); err != nil {
			return err
		}
	case "backup-restic-aws-access-key-id":
		mycluster.Conf.BackupResticAwsAccessKeyId = value
		if err := mycluster.ReloadResticEnv(); err != nil {
			return err
		}
	case "backup-restic-aws-access-secret":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		if err := mycluster.CredentialChain().Set("backup-restic-aws-access-secret", string(val)); err != nil {
			return err
		}
		mycluster.Conf.BackupResticAwsAccessSecret = string(val)
		if err := mycluster.ReloadResticEnv(); err != nil {
			return err
		}
	case "backup-restic-aws-region":
		mycluster.Conf.BackupResticAwsRegion = value
		if err := mycluster.ReloadResticEnv(); err != nil {
			return err
		}
	case "backup-restic-aws-endpoint":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		mycluster.Conf.BackupResticAwsEndpoint = string(val)
		if err := mycluster.ReloadResticEnv(); err != nil {
			return err
		}
	case "backup-restic-aws-bucket":
		mycluster.Conf.BackupResticAwsBucket = value
		if err := mycluster.ReloadResticEnv(); err != nil {
			return err
		}
	case "backup-restic-aws-prefix":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		mycluster.Conf.BackupResticAwsPrefix = string(val)
		if err := mycluster.ReloadResticEnv(); err != nil {
			return err
		}
	case "backup-restic-s3-mode":
		if err := mycluster.Conf.ValidateResticS3Mode(value); err != nil {
			return fmt.Errorf("invalid backup-restic-s3-mode: %w", err)
		}
		mycluster.Conf.BackupResticS3Mode = value
		if err := mycluster.ReloadResticEnv(); err != nil {
			return err
		}
	case "backup-restic-additional-env":
		if err := cluster.ValidateResticAdditionalEnvOverrides(value); err != nil {
			return fmt.Errorf("invalid backup-restic-additional-env: %w", err)
		}
		mycluster.Conf.BackupResticAdditionalEnv = value
		if err := mycluster.ReloadResticEnv(); err != nil {
			return err
		}
	case "backup-restic-password":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		newval := string(val)
		if mycluster.Conf.BackupRestic {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Restic backup is already enabled, testing new password validity")

			// Test if new password is valid. If yes, can be used directly
			err = mycluster.ResticManager.TestPassword(newval)
			// If not valid, test if old password is valid (rotate password)
			if err != nil {
				err2 := mycluster.ResticManager.TestPassword(mycluster.Conf.GetDecryptedValue("backup-restic-password"))
				if err2 == nil {
					mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Old restic password is valid, rotating password to new one")

					// Old password is valid, we can use it to rotate password using ChangeResticRepoPassword
					err = mycluster.ChangeResticRepoPassword(newval)
					if err != nil {
						mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Unable to change restic password: "+err.Error())
						return errors.New("Unable to change restic password: " + err.Error())
					}
				} else {
					// Old password is not valid, just use new password (maybe first time setup)
					// If both old and new password are not valid, this will be detected later when trying to do a backup
					mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Both old and new restic password are not valid, assuming first time setup")
					if err := mycluster.SetResticPassword(newval); err != nil {
						return err
					}
				}
			} else {
				mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "New restic password is valid, using it")
				if err := mycluster.SetResticPassword(newval); err != nil {
					return err
				}
			}
		} else {
			if err := mycluster.SetResticPassword(newval); err != nil {
				return err
			}
		}

		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Restic password updated")

	case "backup-mydumper-options":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		mycluster.Conf.BackupMyDumperOptions = string(val)
	case "backup-mydumper-regex":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		mycluster.Conf.BackupMyDumperRegex = string(val)
	case "backup-myloader-options":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		mycluster.Conf.BackupMyLoaderOptions = string(val)
	case "backup-mysqldump-options":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		mycluster.Conf.BackupMysqldumpOptions = string(val)
	case "backup-mysqlclient-options":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		mycluster.Conf.BackupMysqlclientOptions = string(val)
	case "backup-mysqldump-path", "backup-mysqlclient-path", "backup-mysqlbinlog-path":
		// the cluster's own dump and restore clients (a MySQL cluster needs MySQL ones); the
		// client-dependent options follow the binary, its version is read again
		_, storeValue, err := resolveExecutablePath(value, name)
		if err != nil {
			return err
		}
		switch name {
		case "backup-mysqldump-path":
			mycluster.Conf.BackupMysqldumpPath = storeValue
		case "backup-mysqlclient-path":
			mycluster.Conf.BackupMysqlclientPath = storeValue
		default:
			mycluster.Conf.BackupMysqlbinlogPath = storeValue
		}
		mycluster.RefreshDBClientVersions()
	case "backup-verification-level":
		if err := mycluster.SetBackupVerificationLevel(value); err != nil {
			return err
		}
	case "backup-verification-timeout":
		if err := mycluster.SetBackupVerificationTimeout(value); err != nil {
			return err
		}
	case "backup-discovery-candidate-max":
		if err := mycluster.SetBackupDiscoveryCandidateMax(value); err != nil {
			return err
		}
	case "backup-verification-host":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		mycluster.Conf.BackupVerificationHost = string(val)
	case "backup-verification-credential":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		if err := mycluster.SetBackupVerificationCredential(string(val)); err != nil {
			return err
		}
	case "replication-manager-cli-path":
		_, storeValue, err := resolveExecutablePath(value, "replication-manager-cli-path")
		if err != nil {
			return err
		}
		mycluster.Conf.ReplicationManagerCliPath = storeValue
	case "backup-logical-post-script":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		mycluster.Conf.BackupLogicalPostScript = string(val)
	case "backup-physical-post-script":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		mycluster.Conf.BackupPhysicalPostScript = string(val)
	case "cloud18-monthly-infra-cost":
		val, _ := strconv.ParseFloat(value, 64)
		mycluster.Conf.Cloud18MonthlyInfraCost = val
	case "cloud18-monthly-license-cost":
		val, _ := strconv.ParseFloat(value, 64)
		mycluster.Conf.Cloud18MonthlyLicenseCost = val
	case "cloud18-monthly-sysops-cost":
		val, _ := strconv.ParseFloat(value, 64)
		mycluster.Conf.Cloud18MonthlySysopsCost = val
	case "cloud18-monthly-dbops-cost":
		val, _ := strconv.ParseFloat(value, 64)
		mycluster.Conf.Cloud18MonthlyDbopsCost = val
	case "cloud18-cost-currency":
		mycluster.Conf.Cloud18CostCurrency = value
	case "cloud18-database-read-write-split-srv-record":
		mycluster.SetCloud18DatabaseReadWriteSplitSrvRecord(value)
	case "cloud18-database-read-srv-record":
		mycluster.SetCloud18DatabaseReadSrvRecord(value)
	case "cloud18-database-read-write-srv-record":
		mycluster.SetCloud18DatabaseReadWriteSrvRecord(value)
	case "cloud18-dba-user-credentials":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		err = mycluster.SetDatabaseCredentials("dba", string(val))
		if err != nil {
			return err
		}
	case "cloud18-sponsor-user-credentials":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		err = mycluster.SetDatabaseCredentials("sponsor", string(val))
		if err != nil {
			return err
		}
	case "cloud18-cloud18-dbops":
		if value != "" && value != mycluster.Conf.Cloud18GitUser {
			dbops := repman.CreateDBOpsForm(value)
			if dbuser, ok := mycluster.GetAPIUsers()[value]; !ok {
				err = mycluster.AddUser(dbops, mycluster.Conf.Cloud18GitUser, true)
			} else {
				dbops.Grants = mycluster.AppendGrants(dbops.Grants, &dbuser)
				dbops.Roles = mycluster.AppendRoles(dbops.Roles, &dbuser)
				err = mycluster.UpdateUser(dbops, mycluster.Conf.Cloud18GitUser, true)
			}

			if err != nil {
				return err
			}

			mycluster.Conf.Cloud18DbOps = value
		}
	case "backup-save-script":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		mycluster.Conf.BackupSaveScript = string(val)
	case "backup-load-script":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		mycluster.Conf.BackupLoadScript = string(val)
	case "topology-staging-refresh-script":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		mycluster.Conf.TopologyStagingRefreshScript = string(val)
	case "topology-staging-post-detach-script":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		mycluster.Conf.TopologyStagingPostDetachScript = string(val)
	case "replication-multisource-head-clusters":
		mycluster.Conf.ReplicationMultisourceHeadClusters = value
	case "replication-ssl-ca":
		mycluster.Conf.ReplicationSSLCa = strings.TrimSpace(value)
	case "replication-source-name":
		mycluster.Conf.MasterConn = value
	case "prov-db-domain":
		// GTID domain id of the rendered configuration (gtid_domain_id); a staging cluster
		// takes its parent's + 1 (#1988)
		if _, err := strconv.ParseUint(value, 10, 32); err != nil {
			return fmt.Errorf("prov-db-domain must be a non-negative integer: %s", value)
		}
		mycluster.Conf.ProvDomain = value
	case "replication-master-retry-count":
		val, _ := strconv.Atoi(value)
		mycluster.Conf.MasterRetryCount = val
	case "force-slave-heartbeat-time":
		// the period force-slave-heartbeat sets, and above which WARN0050 warns (#2208)
		val, err := strconv.Atoi(value)
		if err != nil || val < 1 {
			return fmt.Errorf("force-slave-heartbeat-time must be a whole number of seconds, at least 1: %q", value)
		}
		mycluster.Conf.ForceSlaveHeartbeatTime = val
	case "db-servers-tls-ssl-mode":
		mycluster.Conf.HostsTlsSslMode = value
	case "haproxy-mode":
		switch value {
		case "standby", "runtimeapi", "externalcheck", "dataplaneapi":
			// Refresh() reads HaproxyMode live every tick, so changing it while provisioned would drift from the deployed config.
			changed := value != mycluster.Conf.HaproxyMode
			if changed && mycluster.HasProvisionedHaproxy() {
				return fmt.Errorf("haproxy-mode: cannot change from %q to %q while a proxy is already provisioned -- unprovision it, then change this and provision again", mycluster.Conf.HaproxyMode, value)
			}
			mycluster.Conf.HaproxyMode = value
			if changed {
				mycluster.SetProxiesReprovCookie()
			}
		default:
			return fmt.Errorf("invalid value for haproxy-mode: %q, expected one of standby, runtimeapi, externalcheck, dataplaneapi", value)
		}
	case "haproxy-write-port", "haproxy-read-port", "haproxy-stat-port", "haproxy-api-port":
		port, convErr := strconv.Atoi(value)
		if convErr != nil || port < 1 || port > 65535 {
			return fmt.Errorf("invalid value for %s: %q, port must be between 1 and 65535", name, value)
		}
		switch name {
		case "haproxy-write-port":
			mycluster.Conf.HaproxyWritePort = port
		case "haproxy-read-port":
			mycluster.Conf.HaproxyReadPort = port
		case "haproxy-stat-port":
			mycluster.Conf.HaproxyStatPort = port
		case "haproxy-api-port":
			mycluster.Conf.HaproxyAPIPort = port
		}
	case "haproxy-ip-write-bind":
		mycluster.Conf.HaproxyWriteBindIp = value
	case "haproxy-ip-read-bind":
		mycluster.Conf.HaproxyReadBindIp = value
	case "haproxy-binary-path":
		mycluster.Conf.HaproxyBinaryPath = value
	case "haproxy-api-read-backend":
		mycluster.Conf.HaproxyAPIReadBackend = value
	case "haproxy-api-write-backend":
		mycluster.Conf.HaproxyAPIWriteBackend = value
	case "haproxy-staging-backend":
		mycluster.Conf.HaproxyStagingBackend = value
	case "haproxy-user":
		mycluster.Conf.HaproxyUser = value
	case "haproxy-password":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return errors.New("unable to decode")
		}
		if err := mycluster.CredentialChain().Set("haproxy-password", string(val)); err != nil {
			return err
		}
		mycluster.Conf.HaproxyPassword = string(val)

	case "maxscale-mode":
		switch value {
		case "auto", "legacy", "pinloki":
			changed := value != mycluster.Conf.MxsMode
			mycluster.Conf.MxsMode = value
			if changed {
				mycluster.SetProxiesReprovCookie()
			}
		default:
			return fmt.Errorf("invalid value for maxscale-mode: %q, expected one of auto, legacy, pinloki", value)
		}
	case "maxscale-get-info-method":
		switch value {
		case "maxadmin", "maxinfo":
			mycluster.Conf.MxsGetInfoMethod = value
		default:
			return fmt.Errorf("invalid value for maxscale-get-info-method: %q, expected one of maxadmin, maxinfo", value)
		}
	case "maxscale-servers":
		mycluster.Conf.MxsHost = value
	case "maxscale-port":
		port, convErr := strconv.Atoi(value)
		if convErr != nil || port < 1 || port > 65535 {
			return fmt.Errorf("invalid value for maxscale-port: %q, port must be between 1 and 65535", value)
		}
		mycluster.Conf.MxsPort = value
	case "maxscale-rest-port", "maxscale-write-port", "maxscale-read-port", "maxscale-read-write-port", "maxscale-binlog-port":
		port, convErr := strconv.Atoi(value)
		if convErr != nil || port < 1 || port > 65535 {
			return fmt.Errorf("invalid value for %s: %q, port must be between 1 and 65535", name, value)
		}
		switch name {
		case "maxscale-rest-port":
			mycluster.Conf.MxsRestPort = port
		case "maxscale-write-port":
			mycluster.Conf.MxsWritePort = port
		case "maxscale-read-port":
			mycluster.Conf.MxsReadPort = port
		case "maxscale-read-write-port":
			mycluster.Conf.MxsReadWritePort = port
		case "maxscale-binlog-port":
			mycluster.Conf.MxsBinlogPort = port
		}

	// Switches
	case "verbose":
		mycluster.Conf.Verbose = applyIsActive(mycluster.Conf.Verbose, isactive)
	case "failover-mode":
		mycluster.SetInteractive(applyIsActive(mycluster.Conf.Interactive, isactive))
	case "failover-readonly-state":
		mycluster.SetReadOnly(applyIsActive(mycluster.Conf.ReadOnly, isactive))
		mycluster.Configurator.Init(*mycluster.Conf, mycluster.Logrus)
	case "failover-restart-unsafe":
		mycluster.Conf.FailRestartUnsafe = applyIsActive(mycluster.Conf.FailRestartUnsafe, isactive)
	case "failover-at-sync":
		mycluster.Conf.FailSync = applyIsActive(mycluster.Conf.FailSync, isactive)
	case "failover-divergent-data":
		mycluster.Conf.FailoverDivergentData = applyIsActive(mycluster.Conf.FailoverDivergentData, isactive)
	case "force-slave-no-gtid-mode":
		mycluster.Conf.ForceSlaveNoGtid = applyIsActive(mycluster.Conf.ForceSlaveNoGtid, isactive)
	case "switchover-lower-release":
		mycluster.Conf.SwitchLowerRelease = applyIsActive(mycluster.Conf.SwitchLowerRelease, isactive)
	case "failover-event-status":
		mycluster.Conf.FailEventStatus = applyIsActive(mycluster.Conf.FailEventStatus, isactive)
	case "failover-event-scheduler":
		mycluster.Conf.FailEventScheduler = applyIsActive(mycluster.Conf.FailEventScheduler, isactive)
	case "delay-stat-capture":
		mycluster.Conf.DelayStatCapture = applyIsActive(mycluster.Conf.DelayStatCapture, isactive)
		if !mycluster.Conf.DelayStatCapture {
			mycluster.Conf.FailoverCheckDelayStat = false
			mycluster.Conf.PrintDelayStat = false
			mycluster.Conf.PrintDelayStatHistory = false
		}
	case "print-delay-stat":
		mycluster.Conf.PrintDelayStat = applyIsActive(mycluster.Conf.PrintDelayStat, isactive)
	case "print-delay-stat-history":
		mycluster.Conf.PrintDelayStatHistory = applyIsActive(mycluster.Conf.PrintDelayStatHistory, isactive)
	case "failover-check-delay-stat":
		mycluster.Conf.FailoverCheckDelayStat = applyIsActive(mycluster.Conf.FailoverCheckDelayStat, isactive)
	case "autorejoin":
		mycluster.Conf.Autorejoin = applyIsActive(mycluster.Conf.Autorejoin, isactive)
	case "autoseed":
		mycluster.Conf.Autoseed = applyIsActive(mycluster.Conf.Autoseed, isactive)
	case "autorejoin-backup-binlog":
		mycluster.Conf.AutorejoinBackupBinlog = applyIsActive(mycluster.Conf.AutorejoinBackupBinlog, isactive)
	case "autorejoin-flashback":
		mycluster.Conf.AutorejoinFlashback = applyIsActive(mycluster.Conf.AutorejoinFlashback, isactive)
	case "autorejoin-async-flashback-drop-binlog":
		mycluster.Conf.AutorejoinAsyncFlashbackDropBinlog = applyIsActive(mycluster.Conf.AutorejoinAsyncFlashbackDropBinlog, isactive)
	case "autorejoin-flashback-on-sync":
		mycluster.Conf.AutorejoinSemisync = applyIsActive(mycluster.Conf.AutorejoinSemisync, isactive)
	case "autorejoin-slave-positional-heartbeat":
		mycluster.Conf.AutorejoinSlavePositionalHeartbeat = applyIsActive(mycluster.Conf.AutorejoinSlavePositionalHeartbeat, isactive)
	case "autorejoin-zfs-flashback":
		mycluster.Conf.AutorejoinZFSFlashback = applyIsActive(mycluster.Conf.AutorejoinZFSFlashback, isactive)
	case "autorejoin-mysqldump":
		mycluster.Conf.AutorejoinMysqldump = applyIsActive(mycluster.Conf.AutorejoinMysqldump, isactive)
	case "autorejoin-logical-backup":
		mycluster.Conf.AutorejoinLogicalBackup = applyIsActive(mycluster.Conf.AutorejoinLogicalBackup, isactive)
	case "autorejoin-physical-backup":
		mycluster.Conf.AutorejoinPhysicalBackup = applyIsActive(mycluster.Conf.AutorejoinPhysicalBackup, isactive)
	case "autorejoin-force-restore":
		mycluster.Conf.AutorejoinForceRestore = applyIsActive(mycluster.Conf.AutorejoinForceRestore, isactive)
	case "switchover-at-sync":
		mycluster.Conf.SwitchSync = applyIsActive(mycluster.Conf.SwitchSync, isactive)
	case "switchover-lock-user-on-freeze":
		mycluster.Conf.SwitchLockUserOnFreeze = applyIsActive(mycluster.Conf.SwitchLockUserOnFreeze, isactive)
	case "check-replication-filters":
		mycluster.Conf.CheckReplFilter = applyIsActive(mycluster.Conf.CheckReplFilter, isactive)
	case "check-replication-state":
		mycluster.Conf.RplChecks = applyIsActive(mycluster.Conf.RplChecks, isactive)
	case "failover-falsepositive-heartbeat":
		mycluster.Conf.CheckFalsePositiveHeartbeat = applyIsActive(mycluster.Conf.CheckFalsePositiveHeartbeat, isactive)
	case "prov-db-create-replication-user":
		mycluster.Conf.ProvDBCreateReplicationUser = applyIsActive(mycluster.Conf.ProvDBCreateReplicationUser, isactive)
	case "failover-falsepositive-heartbeat-timeout":
		val, err := strconv.Atoi(value)
		if err != nil || val < 0 {
			return fmt.Errorf("failover-falsepositive-heartbeat-timeout must be a whole number of seconds: %q", value)
		}
		mycluster.Conf.CheckFalsePositiveHeartbeatTimeout = val
	case "scheduler-db-servers-logical-backup":
		oldValue := mycluster.Conf.SchedulerBackupLogical
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			mycluster.SwitchSchedulerBackupLogical()
		}
	case "scheduler-db-servers-physical-backup":
		oldValue := mycluster.Conf.SchedulerBackupPhysical
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			mycluster.SwitchSchedulerBackupPhysical()
		}
	case "scheduler-db-servers-logs":
		oldValue := mycluster.Conf.SchedulerDatabaseLogs
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			mycluster.SwitchSchedulerDatabaseLogs()
		}
	case "scheduler-jobs-ssh":
		oldValue := mycluster.Conf.SchedulerJobsSSH
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			mycluster.SwitchSchedulerDbJobsSsh()
		}
	case "scheduler-db-servers-logs-table-rotate":
		oldValue := mycluster.Conf.SchedulerDatabaseLogsTableRotate
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			mycluster.SwitchSchedulerDatabaseLogsTableRotate()
		}
	case "scheduler-rolling-restart":
		oldValue := mycluster.Conf.SchedulerRollingRestart
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			mycluster.SwitchSchedulerRollingRestart()
		}
	case "scheduler-rolling-reprov":
		oldValue := mycluster.Conf.SchedulerRollingReprov
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			mycluster.SwitchSchedulerRollingReprov()
		}
	case "scheduler-db-servers-optimize":
		oldValue := mycluster.Conf.SchedulerDatabaseOptimize
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			mycluster.SwitchSchedulerDatabaseOptimize()
		}
	case "scheduler-db-servers-analyze":
		oldValue := mycluster.Conf.SchedulerDatabaseAnalyze
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			mycluster.SwitchSchedulerDatabaseAnalyze()
		}
	case "monitoring-schema-scheduler":
		oldValue := mycluster.Conf.MonitorSchemaScheduler
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			mycluster.SwitchMonitoringSchemaScheduler()
		}
	case "monitoring-checksum-scheduler":
		oldValue := mycluster.Conf.MonitorChecksumScheduler
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			mycluster.SwitchMonitoringChecksumScheduler()
		}
	case "scheduler-alert-disable":
		mycluster.Conf.SchedulerAlertDisable = applyIsActive(mycluster.Conf.SchedulerAlertDisable, isactive)
	case "scheduler-rotate-passwords":
		if applyIsActive(mycluster.Conf.SchedulerRotatePasswords, isactive) != mycluster.Conf.SchedulerRotatePasswords {
			mycluster.SwitchSchedulerRotatePasswords()
		}
	case "monitor-app-product":
		mycluster.Conf.MonitorAppProduct = applyIsActive(mycluster.Conf.MonitorAppProduct, isactive)
	case "prov-app-ipv6-forward":
		mycluster.Conf.ProvAppIPv6Forward = applyIsActive(mycluster.Conf.ProvAppIPv6Forward, isactive)
	case "graphite-metrics":
		mycluster.Conf.GraphiteMetrics = applyIsActive(mycluster.Conf.GraphiteMetrics, isactive)
	case "graphite-embedded":
		mycluster.Conf.GraphiteEmbedded = applyIsActive(mycluster.Conf.GraphiteEmbedded, isactive)
	case "graphite-whitelist":
		mycluster.Conf.GraphiteWhitelist = applyIsActive(mycluster.Conf.GraphiteWhitelist, isactive)
	case "graphite-blacklist":
		mycluster.Conf.GraphiteBlacklist = applyIsActive(mycluster.Conf.GraphiteBlacklist, isactive)
	case "shardproxy-copy-grants":
		mycluster.Conf.MdbsProxyCopyGrants = applyIsActive(mycluster.Conf.MdbsProxyCopyGrants, isactive)
	case "proxysql-copy-grants", "proxysql-bootstrap-users":
		mycluster.Conf.ProxysqlCopyGrants = applyIsActive(mycluster.Conf.ProxysqlCopyGrants, isactive)
	case "proxysql-bootstrap-variables":
		mycluster.Conf.ProxysqlBootstrapVariables = applyIsActive(mycluster.Conf.ProxysqlBootstrapVariables, isactive)
	case "proxysql-bootstrap-hostgroups":
		mycluster.Conf.ProxysqlBootstrapHG = applyIsActive(mycluster.Conf.ProxysqlBootstrapHG, isactive)
	case "proxysql-bootstrap", "proxysql-bootstrap-servers":
		mycluster.Conf.ProxysqlBootstrap = applyIsActive(mycluster.Conf.ProxysqlBootstrap, isactive)
	case "haproxy-api-bootstrap-servers":
		newValue := applyIsActive(mycluster.Conf.HaproxyAPIBootstrapServers, isactive)
		changed := newValue != mycluster.Conf.HaproxyAPIBootstrapServers
		mycluster.Conf.HaproxyAPIBootstrapServers = newValue
		if changed {
			mycluster.SetProxiesReprovCookie()
		}
	case "proxysql-bootstrap-query-rules":
		mycluster.Conf.ProxysqlBootstrapQueryRules = applyIsActive(mycluster.Conf.ProxysqlBootstrapQueryRules, isactive)
	case "proxysql":
		mycluster.Conf.ProxysqlOn = applyIsActive(mycluster.Conf.ProxysqlOn, isactive)
	case "proxy-servers-read-on-master":
		mycluster.Conf.PRXServersReadOnMaster = applyIsActive(mycluster.Conf.PRXServersReadOnMaster, isactive)
		mycluster.Configurator.Init(*mycluster.Conf, mycluster.Logrus)
		mycluster.PushMaxscaleReadOnMaster()
	case "proxy-servers-read-on-master-no-slave":
		mycluster.Conf.PRXServersReadOnMasterNoSlave = applyIsActive(mycluster.Conf.PRXServersReadOnMasterNoSlave, isactive)
		mycluster.Configurator.Init(*mycluster.Conf, mycluster.Logrus)
		mycluster.PushMaxscaleReadOnMaster()
	case "proxy-servers-backend-compression":
		mycluster.Conf.PRXServersBackendCompression = applyIsActive(mycluster.Conf.PRXServersBackendCompression, isactive)
	case "database-heartbeat":
		mycluster.Conf.TestInjectTraffic = applyIsActive(mycluster.Conf.TestInjectTraffic, isactive)
	case "database-heartbeat-staging":
		mycluster.Conf.TestInjectTrafficStaging = applyIsActive(mycluster.Conf.TestInjectTrafficStaging, isactive)
	case "test":
		mycluster.Conf.Test = applyIsActive(mycluster.Conf.Test, isactive)
	case "prov-net-cni":
		mycluster.Conf.ProvNetCNI = applyIsActive(mycluster.Conf.ProvNetCNI, isactive)
	case "prov-kube-image-force-pull":
		mycluster.Conf.ProvKubeImageForcePull = applyIsActive(mycluster.Conf.ProvKubeImageForcePull, isactive)
	case "prov-db-config":
		mycluster.Conf.ProvDBConfig = applyIsActive(mycluster.Conf.ProvDBConfig, isactive)
	case "prov-db-config-preserve":
		mycluster.Conf.ProvDBConfigPreserve = applyIsActive(mycluster.Conf.ProvDBConfigPreserve, isactive)
	case "prov-db-config-single-file":
		mycluster.Conf.ProvDBConfigSingleFile = applyIsActive(mycluster.Conf.ProvDBConfigSingleFile, isactive)
	case "prov-db-config-series-filter":
		mycluster.Conf.ProvDBConfigSeriesFilter = applyIsActive(mycluster.Conf.ProvDBConfigSeriesFilter, isactive)
	case "prov-db-start-fetch-config":
		mycluster.Conf.ProvDbStartFetchConfig = applyIsActive(mycluster.Conf.ProvDbStartFetchConfig, isactive)
		mycluster.CheckNeedConfigFetch()
	case "prov-proxy-start-fetch-config":
		mycluster.Conf.ProvProxyStartFetchConfig = applyIsActive(mycluster.Conf.ProvProxyStartFetchConfig, isactive)
		mycluster.CheckNeedConfigFetch()
	case "prov-proxy-single-failover":
		mycluster.Conf.ProvProxySingleFailover = applyIsActive(mycluster.Conf.ProvProxySingleFailover, isactive)
	case "prov-db-apply-dynamic-config":
		if err := mycluster.SetProvDBApplyDynamicConfig(applyIsActive(mycluster.Conf.ProvDBApplyDynamicConfig, isactive)); err != nil {
			return err
		}
	case "prov-orchestrator-deployment-upgrade-on-start":
		mycluster.Conf.ProvOrchestratorDeploymentUpgradeOnStart = applyIsActive(mycluster.Conf.ProvOrchestratorDeploymentUpgradeOnStart, isactive)
	case "prov-db-upgrade-major-reprov":
		mycluster.Conf.ProvDbUpgradeMajorReprov = applyIsActive(mycluster.Conf.ProvDbUpgradeMajorReprov, isactive)
	case "prov-auto-update-compliance":
		mycluster.Conf.ProvAutoUpdateCompliance = applyIsActive(mycluster.Conf.ProvAutoUpdateCompliance, isactive)
	case "prov-docker-daemon-private":
		mycluster.Conf.ProvDockerDaemonPrivate = applyIsActive(mycluster.Conf.ProvDockerDaemonPrivate, isactive)
	case "prov-object-allow-overwrite":
		mycluster.Conf.ProvObjectAllowOverwrite = applyIsActive(mycluster.Conf.ProvObjectAllowOverwrite, isactive)
	case "backup-restic-aws":
		oldValue := mycluster.Conf.BackupResticAws
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			mode := mycluster.Conf.DeriveBackupArchiveModeFromFlags(mycluster.Conf.BackupRestic, newValue)
			if err = mycluster.SetBackupArchiveMode(mode); err != nil {
				return err
			}
		}
	case "backup-restic":
		oldValue := mycluster.Conf.BackupRestic
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			mode := mycluster.Conf.DeriveBackupArchiveModeFromFlags(newValue, mycluster.Conf.BackupResticAws)
			if err = mycluster.SetBackupArchiveMode(mode); err != nil {
				return err
			}
		}
	case "backup-restic-purge-prune":
		mycluster.Conf.BackupResticPurgePrune = applyIsActive(mycluster.Conf.BackupResticPurgePrune, isactive)
	case "backup-restic-purge-prune-compact":
		mycluster.Conf.BackupResticPurgePruneCompact = applyIsActive(mycluster.Conf.BackupResticPurgePruneCompact, isactive)
	case "backup-restic-purge-prune-repack-cacheable-only":
		mycluster.Conf.BackupResticPurgePruneRepackCacheableOnly = applyIsActive(mycluster.Conf.BackupResticPurgePruneRepackCacheableOnly, isactive)
	case "backup-restic-purge-prune-repack-small":
		mycluster.Conf.BackupResticPurgePruneRepackSmall = applyIsActive(mycluster.Conf.BackupResticPurgePruneRepackSmall, isactive)
	case "backup-restic-purge-prune-repack-uncompressed":
		mycluster.Conf.BackupResticPurgePruneRepackUncompressed = applyIsActive(mycluster.Conf.BackupResticPurgePruneRepackUncompressed, isactive)
	case "backup-binlogs":
		oldValue := mycluster.Conf.BackupBinlogs
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			mycluster.Conf.BackupBinlogs = newValue
			if mycluster.Conf.BackupBinlogs {
				for _, sv := range mycluster.GetServers() {
					go sv.CheckBinaryLogs(true)
				}
			}
		}
	case "compress-backups":
		mycluster.Conf.CompressBackups = applyIsActive(mycluster.Conf.CompressBackups, isactive)
	case "backup-split-mysql-user":
		mycluster.Conf.BackupSplitMysqlUser = applyIsActive(mycluster.Conf.BackupSplitMysqlUser, isactive)
	case "backup-restore-mysql-user":
		mycluster.Conf.BackupRestoreMysqlUser = applyIsActive(mycluster.Conf.BackupRestoreMysqlUser, isactive)
	case "backup-mysqldump-splitdump":
		mycluster.Conf.BackupMysqldumpSplitDump = applyIsActive(mycluster.Conf.BackupMysqldumpSplitDump, isactive)
	case "backup-check-free-space":
		mycluster.Conf.BackupCheckFreeSpace = applyIsActive(mycluster.Conf.BackupCheckFreeSpace, isactive)
	case "backup-snapshot":
		mycluster.Conf.BackupSnapshot = applyIsActive(mycluster.Conf.BackupSnapshot, isactive)
	case "backup-snapshot-unmount":
		mycluster.Conf.BackupSnapshotUnmount = applyIsActive(mycluster.Conf.BackupSnapshotUnmount, isactive)
	case "backup-estimate-size":
		mycluster.Conf.BackupEstimateSize = applyIsActive(mycluster.Conf.BackupEstimateSize, isactive)
	case "backup-encryption":
		mycluster.Conf.BackupEncryption = applyIsActive(mycluster.Conf.BackupEncryption, isactive)
		// Encryption turns secret versioning on: record the current root
		// password on the next tick.
		mycluster.MarkSecretVersionStoreDirty()
	case "monitoring-pause":
		mycluster.Conf.MonitorPause = applyIsActive(mycluster.Conf.MonitorPause, isactive)
	case "monitoring-save-config":
		mycluster.Conf.ConfRewrite = applyIsActive(mycluster.Conf.ConfRewrite, isactive)
	case "monitoring-secret-versioning":
		mycluster.Conf.MonitoringSecretVersioning = applyIsActive(mycluster.Conf.MonitoringSecretVersioning, isactive)
		mycluster.MarkSecretVersionStoreDirty()
	case "monitoring-queries":
		mycluster.Conf.MonitorQueries = applyIsActive(mycluster.Conf.MonitorQueries, isactive)
	case "monitoring-scheduler":
		mycluster.SetMonitoringScheduler(applyIsActive(mycluster.Conf.MonitorScheduler, isactive))
	case "monitoring-schema-change":
		mycluster.Conf.MonitorSchemaChange = applyIsActive(mycluster.Conf.MonitorSchemaChange, isactive)
	case "monitoring-schema-columns":
		mycluster.Conf.MonitorSchemaColumns = applyIsActive(mycluster.Conf.MonitorSchemaColumns, isactive)
	case "monitoring-schema-indexes":
		mycluster.Conf.MonitorSchemaIndexes = applyIsActive(mycluster.Conf.MonitorSchemaIndexes, isactive)
	case "monitoring-schema-events":
		mycluster.Conf.MonitorSchemaEvents = applyIsActive(mycluster.Conf.MonitorSchemaEvents, isactive)
	case "monitoring-schema-on-replicas":
		mycluster.Conf.MonitorSchemaOnReplicas = applyIsActive(mycluster.Conf.MonitorSchemaOnReplicas, isactive)
	case "monitoring-capture":
		mycluster.Conf.MonitorCapture = applyIsActive(mycluster.Conf.MonitorCapture, isactive)
	case "monitoring-innodb-status":
		mycluster.Conf.MonitorInnoDBStatus = applyIsActive(mycluster.Conf.MonitorInnoDBStatus, isactive)
	case "monitoring-variable-diff":
		mycluster.Conf.MonitorVariableDiff = applyIsActive(mycluster.Conf.MonitorVariableDiff, isactive)
	case "monitoring-processlist":
		mycluster.Conf.MonitorProcessList = applyIsActive(mycluster.Conf.MonitorProcessList, isactive)
	case "monitoring-performance-schema-queries":
		mycluster.Conf.MonitorPFSQueries = applyIsActive(mycluster.Conf.MonitorPFSQueries, isactive)
	case "monitoring-performance-schema-queries-period":
		val, _ := strconv.Atoi(value)
		mycluster.Conf.MonitorPFSQueriesPeriod = val
	case "monitoring-performance-schema-queries-explain":
		mycluster.Conf.MonitorPFSQueriesExplain = applyIsActive(mycluster.Conf.MonitorPFSQueriesExplain, isactive)
	case "monitoring-performance-schema-queries-explain-delay":
		val, _ := strconv.Atoi(value)
		mycluster.Conf.MonitorPFSQueriesExplainDelay = val
	case "monitoring-performance-schema-queries-explain-purge-period":
		val, _ := strconv.Atoi(value)
		mycluster.Conf.MonitorPFSQueriesExplainPurgePeriod = val
	case "force-slave-readonly":
		mycluster.Conf.ForceSlaveReadOnly = applyIsActive(mycluster.Conf.ForceSlaveReadOnly, isactive)
	case "force-binlog-row":
		mycluster.Conf.ForceBinlogRow = applyIsActive(mycluster.Conf.ForceBinlogRow, isactive)
	case "force-slave-semisync":
		mycluster.Conf.ForceSlaveSemisync = applyIsActive(mycluster.Conf.ForceSlaveSemisync, isactive)
	// see the switch: the capital H kept for API scripts, to drop at the next major
	case "force-slave-heartbeat", "force-slave-Heartbeat":
		mycluster.Conf.ForceSlaveHeartbeat = applyIsActive(mycluster.Conf.ForceSlaveHeartbeat, isactive)
	case "force-slave-gtid":
		mycluster.Conf.ForceSlaveGtid = applyIsActive(mycluster.Conf.ForceSlaveGtid, isactive)
	case "force-slave-gtid-mode-strict":
		mycluster.Conf.ForceSlaveGtidStrict = applyIsActive(mycluster.Conf.ForceSlaveGtidStrict, isactive)
	case "force-slave-idempotent":
		mycluster.Conf.ForceSlaveIdempotent = applyIsActive(mycluster.Conf.ForceSlaveIdempotent, isactive)
	case "force-slave-strict":
		mycluster.Conf.ForceSlaveStrict = applyIsActive(mycluster.Conf.ForceSlaveStrict, isactive)
	case "force-slave-serialized":
		if isactive != nil {
			if *isactive {
				mycluster.Conf.ForceSlaveParallelMode = "SERIALIZED"
			} else if mycluster.Conf.ForceSlaveParallelMode == "SERIALIZED" {
				mycluster.Conf.ForceSlaveParallelMode = ""
			}
		}
	case "force-slave-minimal":
		if isactive != nil {
			if *isactive {
				mycluster.Conf.ForceSlaveParallelMode = "MINIMAL"
			} else if mycluster.Conf.ForceSlaveParallelMode == "MINIMAL" {
				mycluster.Conf.ForceSlaveParallelMode = ""
			}
		}
	case "force-slave-conservative":
		if isactive != nil {
			if *isactive {
				mycluster.Conf.ForceSlaveParallelMode = "CONSERVATIVE"
			} else if mycluster.Conf.ForceSlaveParallelMode == "CONSERVATIVE" {
				mycluster.Conf.ForceSlaveParallelMode = ""
			}
		}
	case "force-slave-optimistic":
		if isactive != nil {
			if *isactive {
				mycluster.Conf.ForceSlaveParallelMode = "OPTIMISTIC"
			} else if mycluster.Conf.ForceSlaveParallelMode == "OPTIMISTIC" {
				mycluster.Conf.ForceSlaveParallelMode = ""
			}
		}
	case "force-slave-aggressive":
		if isactive != nil {
			if *isactive {
				mycluster.Conf.ForceSlaveParallelMode = "AGGRESSIVE"
			} else if mycluster.Conf.ForceSlaveParallelMode == "AGGRESSIVE" {
				mycluster.Conf.ForceSlaveParallelMode = ""
			}
		}
	case "force-binlog-compress":
		mycluster.Conf.ForceBinlogCompress = applyIsActive(mycluster.Conf.ForceBinlogCompress, isactive)
	case "force-binlog-annotate":
		mycluster.Conf.ForceBinlogAnnotate = applyIsActive(mycluster.Conf.ForceBinlogAnnotate, isactive)
	case "force-binlog-slow-queries":
		mycluster.Conf.ForceBinlogSlowqueries = applyIsActive(mycluster.Conf.ForceBinlogSlowqueries, isactive)
	case "log-sql-in-monitoring":
		oldValue := mycluster.Conf.LogSQLInMonitoring
		newValue := applyIsActive(mycluster.Conf.LogSQLInMonitoring, isactive)
		if oldValue != newValue {
			if newValue {
				mycluster.Conf.LogSQLLevel = 1
			} else {
				mycluster.Conf.LogSQLLevel = 0
			}
			mycluster.Conf.LogSQLInMonitoring = newValue
		}
	case "log-writer-election":
		oldValue := mycluster.Conf.LogWriterElection
		newValue := applyIsActive(mycluster.Conf.LogWriterElection, isactive)
		if oldValue != newValue {
			if newValue {
				mycluster.Conf.LogWriterElectionLevel = 1
			} else {
				mycluster.Conf.LogWriterElectionLevel = 0
			}
			mycluster.Conf.LogWriterElection = newValue
		}
	case "log-sst":
		oldValue := mycluster.Conf.LogSST
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			if newValue {
				mycluster.Conf.LogSSTLevel = 1
			} else {
				mycluster.Conf.LogSSTLevel = 0
			}
			mycluster.Conf.LogSST = newValue
		}
	case "log-heartbeat":
		oldValue := mycluster.Conf.LogHeartbeat
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			if newValue {
				mycluster.Conf.LogHeartbeatLevel = 1
			} else {
				mycluster.Conf.LogHeartbeatLevel = 0
			}
			mycluster.Conf.LogHeartbeat = newValue
		}
	case "log-config-load":
		oldValue := mycluster.Conf.LogConfigLoad
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			if newValue {
				mycluster.Conf.LogConfigLoadLevel = 1
			} else {
				mycluster.Conf.LogConfigLoadLevel = 0
			}
			mycluster.Conf.LogConfigLoad = newValue
		}
	case "log-git":
		oldValue := mycluster.Conf.LogGit
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			if newValue {
				mycluster.Conf.LogGitLevel = 1
			} else {
				mycluster.Conf.LogGitLevel = 0
			}
			mycluster.Conf.LogGit = newValue
		}
	case "log-support":
		oldValue := mycluster.Conf.LogSupport
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			if newValue {
				mycluster.Conf.LogSupportLevel = 1
			} else {
				mycluster.Conf.LogSupportLevel = 0
			}
			mycluster.Conf.LogSupport = newValue
		}
	case "log-backup-stream":
		oldValue := mycluster.Conf.LogBackupStream
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			if newValue {
				mycluster.Conf.LogBackupStreamLevel = 1
			} else {
				mycluster.Conf.LogBackupStreamLevel = 0
			}
			mycluster.Conf.LogBackupStream = newValue
		}
	case "log-orchestrator":
		oldValue := mycluster.Conf.LogOrchestrator
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			if newValue {
				mycluster.Conf.LogOrchestratorLevel = 1
			} else {
				mycluster.Conf.LogOrchestratorLevel = 0
			}
			mycluster.Conf.LogOrchestrator = newValue
		}
	case "log-vault":
		oldValue := mycluster.Conf.LogVault
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			if newValue {
				mycluster.Conf.LogVaultLevel = 1
			} else {
				mycluster.Conf.LogVaultLevel = 0
			}
			mycluster.Conf.LogVault = newValue
		}
	case "log-topology":
		oldValue := mycluster.Conf.LogTopology
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			if newValue {
				mycluster.Conf.LogTopologyLevel = 1
			} else {
				mycluster.Conf.LogTopologyLevel = 0
			}
			mycluster.Conf.LogTopology = newValue
		}
	case "log-proxy":
		oldValue := mycluster.Conf.LogProxy
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			if newValue {
				mycluster.Conf.LogProxyLevel = 1
			} else {
				mycluster.Conf.LogProxyLevel = 0
			}
			mycluster.Conf.LogProxy = newValue
		}
	case "proxysql-debug":
		oldValue := mycluster.Conf.ProxysqlDebug
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			if newValue {
				mycluster.Conf.ProxysqlLogLevel = 1
			} else {
				mycluster.Conf.ProxysqlLogLevel = 0
			}
			mycluster.Conf.ProxysqlDebug = newValue
		}
	case "haproxy-debug":
		oldValue := mycluster.Conf.HaproxyDebug
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			if newValue {
				mycluster.Conf.HaproxyLogLevel = 1
			} else {
				mycluster.Conf.HaproxyLogLevel = 0
			}
			mycluster.Conf.HaproxyDebug = newValue
		}
	case "proxyjanitor-debug":
		oldValue := mycluster.Conf.ProxyJanitorDebug
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			if newValue {
				mycluster.Conf.ProxyJanitorLogLevel = 1
			} else {
				mycluster.Conf.ProxyJanitorLogLevel = 0
			}
			mycluster.Conf.ProxyJanitorDebug = newValue
		}
	case "maxscale-debug":
		oldValue := mycluster.Conf.MxsDebug
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			if newValue {
				mycluster.Conf.MxsLogLevel = 1
			} else {
				mycluster.Conf.MxsLogLevel = 0
			}
			mycluster.Conf.MxsDebug = newValue
		}
	case "force-binlog-purge":
		mycluster.Conf.ForceBinlogPurge = applyIsActive(mycluster.Conf.ForceBinlogPurge, isactive)
	case "force-binlog-purge-on-restore":
		mycluster.Conf.ForceBinlogPurgeOnRestore = applyIsActive(mycluster.Conf.ForceBinlogPurgeOnRestore, isactive)
	case "force-binlog-purge-replicas":
		mycluster.Conf.ForceBinlogPurgeReplicas = applyIsActive(mycluster.Conf.ForceBinlogPurgeReplicas, isactive)
	case "multi-master-concurrent-write":
		mycluster.Conf.MultiMasterConcurrentWrite = applyIsActive(mycluster.Conf.MultiMasterConcurrentWrite, isactive)
	case "multi-master-ring-unsafe":
		mycluster.Conf.MultiMasterRingUnsafe = applyIsActive(mycluster.Conf.MultiMasterRingUnsafe, isactive)
	case "dynamic-topology":
		mycluster.Conf.DynamicTopology = applyIsActive(mycluster.Conf.DynamicTopology, isactive)
	case "replication-no-relay":
		mycluster.Conf.ReplicationNoRelay = applyIsActive(mycluster.Conf.ReplicationNoRelay, isactive)
	case "prov-db-force-write-config":
		oldValue := mycluster.Conf.ProvDBForceWriteConfig
		newValue := applyIsActive(oldValue, isactive)
		if oldValue != newValue {
			mycluster.Conf.ProvDBForceWriteConfig = newValue
			if newValue {
				mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Configurator force write config files activated. Will replace config files on next provision.")
			} else {
				mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Configurator force write config files de-activated. Will create config files with suffix (.new) for conflicting files on next provision.")
			}
		}
	case "backup-keep-until-valid":
		mycluster.Conf.BackupKeepUntilValid = applyIsActive(mycluster.Conf.BackupKeepUntilValid, isactive)
	case "backup-archive-remove-original":
		mycluster.Conf.BackupArchiveRemoveOriginal = applyIsActive(mycluster.Conf.BackupArchiveRemoveOriginal, isactive)
	case "backup-streaming":
		mycluster.Conf.BackupStreaming = applyIsActive(mycluster.Conf.BackupStreaming, isactive)
		go mycluster.RefreshBackupMount()
	case "backup-discovery":
		mycluster.Conf.BackupDiscovery = applyIsActive(mycluster.Conf.BackupDiscovery, isactive)
	case "backup-verification":
		mycluster.Conf.BackupVerification = applyIsActive(mycluster.Conf.BackupVerification, isactive)
	case "backup-verification-registered-proven":
		mycluster.Conf.BackupVerificationRegisteredProven = applyIsActive(mycluster.Conf.BackupVerificationRegisteredProven, isactive)
	case "mail-smtp-tls-skip-verify":
		mycluster.Conf.MailSMTPTLSSkipVerify = applyIsActive(mycluster.Conf.MailSMTPTLSSkipVerify, isactive)
	case "alert-alertmanager":
		mycluster.Conf.AlertAlertmanager = applyIsActive(mycluster.Conf.AlertAlertmanager, isactive)
	case "alert-alertmanager-tls-skip-verify":
		mycluster.Conf.AlertAlertmanagerTLSSkipVerify = applyIsActive(mycluster.Conf.AlertAlertmanagerTLSSkipVerify, isactive)
	case "alert-telegram":
		mycluster.Conf.AlertTelegram = applyIsActive(mycluster.Conf.AlertTelegram, isactive)
	case "cloud18-shared":
		mycluster.Conf.Cloud18Shared = applyIsActive(mycluster.Conf.Cloud18Shared, isactive)
	case "cloud18-marketplace-bau-client-storage":
		mycluster.Conf.Cloud18MarketplaceBAUClientStorage = applyIsActive(mycluster.Conf.Cloud18MarketplaceBAUClientStorage, isactive)
	case "cloud18-open-dbops":
		mycluster.Conf.Cloud18OpenDbops = applyIsActive(mycluster.Conf.Cloud18OpenDbops, isactive)
	case "cloud18-open-sysops":
		mycluster.Conf.Cloud18OpenSysops = applyIsActive(mycluster.Conf.Cloud18OpenSysops, isactive)
	case "topology-staging":
		mycluster.Conf.TopologyStaging = applyIsActive(mycluster.Conf.TopologyStaging, isactive)
	case "analyze-use-persistent":
		mycluster.Conf.AnalyzeUsePersistent = applyIsActive(mycluster.Conf.AnalyzeUsePersistent, isactive)
	case "log-plugin":
		mycluster.Conf.LogPlugin = applyIsActive(mycluster.Conf.LogPlugin, isactive)
	case "log-level-plugin":
		v, _ := strconv.Atoi(value)
		mycluster.Conf.LogPluginLevel = v
	case "prov-app-template-repo":
		mycluster.Conf.ProvAppTemplateRepo = value
	case "prov-app-template-repo-branch":
		mycluster.Conf.ProvAppTemplateRepoBranch = value
	case "prov-app-template-repo-user":
		mycluster.Conf.ProvAppTemplateRepoUser = value
	case "prov-app-template-repo-password":
		val, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return fmt.Errorf("unable to base64-decode value: %w", err)
		}
		if err := mycluster.CredentialChain().Set("prov-app-template-repo-password", string(val)); err != nil {
			return err
		}
		mycluster.Conf.ProvAppTemplateRepoPassword = string(val)
	case "prov-app-template-repo-timeout":
		parsedTimeout, err := parseProvAppTemplateRepoTimeout(value)
		if err != nil {
			return err
		}
		mycluster.Conf.ProvAppTemplateRepoTimeout = parsedTimeout
	case "prov-app-sizing-mode":
		trimmed := strings.TrimSpace(strings.ToLower(value))
		switch trimmed {
		case "", config.AppSizingModeUnit, config.AppSizingModeManual:
			mycluster.Conf.ProvAppSizingMode = trimmed
		default:
			return fmt.Errorf("prov-app-sizing-mode must be empty, 'unit', or 'manual'")
		}
	default:
		// Check if this is a plugin-config key: "plugin-config-<pluginname>-<key>"
		// e.g. "plugin-config-errorlog-timeframe-hours"      → PluginConfig["errorlog"]["timeframe-hours"]
		//      "plugin-config-plugin-connection-storm-sleep-ratio-threshold"
		//                                                     → PluginConfig["plugin-connection-storm"]["sleep-ratio-threshold"]
		//
		// SplitN(rest, "-", 2) is wrong for plugin names that contain hyphens (all external
		// plugins are named "plugin-*").  Instead we match against the registered plugin names
		// and pick the longest match so that the plugin name and config key are unambiguous.
		if strings.HasPrefix(name, "plugin-config-") {
			rest := strings.TrimPrefix(name, "plugin-config-")
			var matchedPlugin, matchedKey string
			for _, p := range mycluster.PluginRegistry().All() {
				pname := p.Name()
				prefix := pname + "-"
				if strings.HasPrefix(rest, prefix) && len(pname) > len(matchedPlugin) {
					matchedPlugin = pname
					matchedKey = strings.TrimPrefix(rest, prefix)
				}
			}
			if matchedPlugin != "" && matchedKey != "" {
				// copy on write: the cluster JSON and the plugins read the published maps
				// without a lock, a map written while one is marshaled kills the process
				pluginConfig := maps.Clone(mycluster.Conf.PluginConfig)
				if pluginConfig == nil {
					pluginConfig = make(map[string]map[string]string)
				}
				settings := maps.Clone(pluginConfig[matchedPlugin])
				if settings == nil {
					settings = make(map[string]string)
				}
				settings[matchedKey] = value
				pluginConfig[matchedPlugin] = settings
				mycluster.Conf.PluginConfig = pluginConfig
				mycluster.ConfigManager.SaveConfig(mycluster, false)
				return nil
			}
		}
		return errors.New("setting not found")
	}
	if trackedSecretSnapshotChanged(trackedSecretsBefore, mycluster.TrackedSecretCompareSnapshot()) {
		mycluster.MarkSecretVersionStoreDirty()
	}
	// the configurator renders the servers' config files from its own copy of the settings
	// (prov-db-memory-shared-pct, prov-db-memory-threaded-pct, every prov-db-* it reads): a
	// change reaches the next rendered cnf, not only the next start of replication-manager
	mycluster.RefreshConfigurator()
	mycluster.ConfigManager.SaveConfig(mycluster, false)
	return nil
}

func trackedSecretSnapshotChanged(before, after map[string]string) bool {
	if len(before) != len(after) {
		return true
	}

	for k, v := range before {
		if after[k] != v {
			return true
		}
	}

	return false
}

type ReloadPlanRequest struct {
	Download *bool `json:"download"`
}

func shouldDownloadFromRequest(r *http.Request) bool {
	if r == nil || r.Body == nil {
		return true
	}
	var payload ReloadPlanRequest
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		if errors.Is(err, io.EOF) {
			return true
		}
		return true
	}
	if payload.Download == nil {
		return true
	}
	return *payload.Download
}

// handlerMuxReloadPlans handles the reloading of cluster plans.
// @Summary Reload cluster plans
// @Description This endpoint reloads the cluster plans for all clusters.
// @Tags ClusterActions
// @Param body body ReloadPlanRequest false "Reload plan repository options"
// @Success 200 {string} string "Successfully reloaded plans"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/settings/actions/reload-clusters-plans [post]
func (repman *ReplicationManager) handlerMuxReloadPlans(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	shouldDownload := shouldDownloadFromRequest(r)

	var mycluster *cluster.Cluster
	for _, v := range repman.Clusters {
		if v != nil {
			mycluster = v
			break
		}
	}

	if mycluster != nil {
		valid, apiuser := repman.IsValidClusterACL(r, mycluster)
		if valid {
			if shouldDownload {
				repman.InitServicePlans()
			}
			applied, skipped := 0, 0
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
				"reload-clusters-plans triggered by user %q (download=%v) over %d clusters", apiuser, shouldDownload, len(repman.Clusters))
			for _, cl := range repman.Clusters {
				//Don't print error with no valid ACL
				if cl.IsURLPassACL(apiuser, r.URL.Path, false) {
					hosts := 0
					if cl.Conf.Hosts != "" {
						hosts = len(strings.Split(cl.Conf.Hosts, ","))
					}
					err := cl.SetServicePlan(cl.Conf.ProvServicePlan)
					applied++
					if err != nil {
						repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
							"reload-clusters-plans plan %q on cluster %q returned %q (monitored hosts=%d) -> price (SetServicePlanInfos) NOT applied on this path; use reload-clusters-plan-info", cl.Conf.ProvServicePlan, cl.Name, err.Error(), hosts)
					} else {
						repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
							"reload-clusters-plans APPLIED plan %q on cluster %q (monitored hosts=%d) infra=%g license=%g sysops=%g dbops=%g %s", cl.Conf.ProvServicePlan, cl.Name, hosts,
							cl.Conf.Cloud18MonthlyInfraCost, cl.Conf.Cloud18MonthlyLicenseCost, cl.Conf.Cloud18MonthlySysopsCost, cl.Conf.Cloud18MonthlyDbopsCost, cl.Conf.Cloud18CostCurrency)
					}
				} else {
					skipped++
					repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
						"reload-clusters-plans SKIPPED cluster %q: user %q lacks 'global' ACL grant (plan %q not applied)", cl.Name, apiuser, cl.Conf.ProvServicePlan)
				}
			}
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
				"reload-clusters-plans done for user %q: %d applied, %d skipped", apiuser, applied, skipped)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("Successfully reloaded plans"))
		} else {
			http.Error(w, fmt.Sprintf("User doesn't have required ACL for global setting: %s", r.URL.Path), http.StatusForbidden)
			return
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxReloadPlansInfo handles the reloading of cluster plan information.
// @Summary Reload cluster plan information (all clusters)
// @Description This endpoint reloads the cluster plan information for all clusters without reapplying plans.
// @Tags ClusterActions
// @Param body body ReloadPlanRequest false "Reload plan repository options"
// @Success 200 {string} string "Successfully reloaded plan information"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/settings/actions/reload-clusters-plan-info [post]
func (repman *ReplicationManager) handlerMuxReloadPlansInfo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	shouldDownload := shouldDownloadFromRequest(r)

	var mycluster *cluster.Cluster
	for _, v := range repman.Clusters {
		if v != nil {
			mycluster = v
			break
		}
	}

	if mycluster != nil {
		valid, apiuser := repman.IsValidClusterACL(r, mycluster)
		if valid {
			if shouldDownload {
				repman.InitServicePlans()
			}
			applied, skipped := 0, 0
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
				"reload-clusters-plan-info triggered by user %q (download=%v) over %d clusters", apiuser, shouldDownload, len(repman.Clusters))
			for _, cl := range repman.Clusters {
				//Don't print error with no valid ACL
				if cl.IsURLPassACL(apiuser, r.URL.Path, false) {
					err := cl.SetServicePlanInfos(cl.Conf.ProvServicePlan)
					applied++
					repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
						"reload-clusters-plan-info APPLIED plan %q on cluster %q -> infra=%g license=%g sysops=%g dbops=%g %s (err=%v)",
						cl.Conf.ProvServicePlan, cl.Name,
						cl.Conf.Cloud18MonthlyInfraCost, cl.Conf.Cloud18MonthlyLicenseCost, cl.Conf.Cloud18MonthlySysopsCost, cl.Conf.Cloud18MonthlyDbopsCost, cl.Conf.Cloud18CostCurrency, err)
				} else {
					skipped++
					repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
						"reload-clusters-plan-info SKIPPED cluster %q: user %q lacks 'global' ACL grant (plan %q price not applied)", cl.Name, apiuser, cl.Conf.ProvServicePlan)
				}
			}
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
				"reload-clusters-plan-info done for user %q: %d applied, %d skipped", apiuser, applied, skipped)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("Successfully reloaded plan information"))
		} else {
			http.Error(w, fmt.Sprintf("User doesn't have required ACL for global setting: %s", r.URL.Path), http.StatusForbidden)
			return
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxReloadPlanInfo handles the reloading of cluster plan information.
// @Summary Reload cluster plan information
// @Description This endpoint reloads the cluster plan information for the specified cluster.
// @Tags ClusterActions
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Successfully reloaded plan information"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/settings/actions/reload-plan-info [post]
func (repman *ReplicationManager) handlerMuxReloadPlanInfo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		// Intentionally skip download toggle here to avoid global plan repo reload side effects.
		mycluster.SetServicePlanInfos(mycluster.Conf.ProvServicePlan)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("Successfully reloaded plan information"))
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxAddTypeTag puts a configurator tag of a type in force for the user.
// @Summary Add a configurator tag of a type to a cluster
// @Description Puts a tag of a configurator type (db, proxy, postgres, php, manticore, clickhouse, elasticsearch, kafka, valkey, memcached, rabbitmq) in force for the cluster (prov-<type>-tags), claimed by the user. The db tags are applied live or by restart as before, the proxy tags restart the proxies, the other types' apps are marked for a reprovision (their files render the tag). A tag that excludes one in force held by another consumer (an analytic index) is refused with 409 and the config state WARN0382.
// @Tags ClusterTags
// @Produce plain
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param type path string true "Configurator type (db, proxy, manticore...)"
// @Param tagValue path string true "Tag Value"
// @Success 200 {string} string "Tag added"
// @Failure 400 {string} string "Unknown type or empty tag"
// @Failure 403 {string} string "No valid ACL"
// @Failure 409 {string} string "Conflicts with a tag held by another consumer"
// @Failure 500 {string} string "Cluster Not Found"
// @Router /api/clusters/{clusterName}/settings/actions/add-tag/{type}/{tagValue} [post]
func (repman *ReplicationManager) handlerMuxAddTypeTag(w http.ResponseWriter, r *http.Request) {
	repman.handleTypeTag(w, r, true)
}

// handlerMuxDropTypeTag removes a configurator tag of a type for the user.
// @Summary Drop a configurator tag of a type from a cluster
// @Description Removes a tag of a configurator type from the cluster (prov-<type>-tags), with the effects of its type (see add-tag). Refused with 409 while another consumer (an analytic index) claims it.
// @Tags ClusterTags
// @Produce plain
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param type path string true "Configurator type (db, proxy, manticore...)"
// @Param tagValue path string true "Tag Value"
// @Success 200 {string} string "Tag dropped"
// @Failure 400 {string} string "Unknown type"
// @Failure 403 {string} string "No valid ACL"
// @Failure 409 {string} string "Claimed by another consumer"
// @Failure 500 {string} string "Cluster Not Found"
// @Router /api/clusters/{clusterName}/settings/actions/drop-tag/{type}/{tagValue} [post]
func (repman *ReplicationManager) handlerMuxDropTypeTag(w http.ResponseWriter, r *http.Request) {
	repman.handleTypeTag(w, r, false)
}

// handleTypeTag is the add (add true) or the drop of a type's tag by the user.
func (repman *ReplicationManager) handleTypeTag(w http.ResponseWriter, r *http.Request, add bool) {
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
	t, tag := vars["type"], vars["tagValue"]
	if !configurator.IsType(t) || strings.TrimSpace(tag) == "" {
		http.Error(w, fmt.Sprintf("configurator type %q and a tag expected (%s)", t, strings.Join(configurator.Types(), ", ")), http.StatusBadRequest)
		return
	}
	var err error
	if add {
		err = mycluster.AddTypeTag(t, tag, configurator.ClaimUser)
	} else {
		err = mycluster.DropTypeTag(t, tag, configurator.ClaimUser)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
}

// handlerMuxGetTagContent returns the config file content for a configurator tag,
// read from the first server's generated config on disk, together with
// documentation links for each variable (enterprise-only section).
//
// The response is JSON:
//
//	{
//	  "tag": "semisync",
//	  "content": "[mysqld]\nrpl_semi_sync_master_enabled=ON\n...",
//	  "doc_help": { "variables": [...], "unknown_variables": [...] }  // only on paid plans
//	}
//
// @Summary Get the content of a configurator tag
// @Description What a configurator tag writes. Without type (or type db): the database tag's cnf content and the documentation links of its variables. With type (an app configurator type: clickhouse, valkey, manticore...): each file the tag's rulesets write in that type's moduleset, under a "# <path>" line, its tokens unrendered; 404 for a tag that writes no file (a DDL tag of a CDC destination).
// @Tags ClusterTags
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param tagName path string true "Tag Name"
// @Param type query string false "Configurator type (db when empty)"
// @Success 200 {object} map[string]interface{} "tag, content, doc_help"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "Cluster Not Found or no content for the tag"
// @Router /api/clusters/{clusterName}/configurator/tags/{tagName}/content [get]
func (repman *ReplicationManager) handlerMuxGetTagContent(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "Cluster Not Found", http.StatusNotFound)
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}

	tagName := vars["tagName"]

	// an app configurator type: the files its tag writes in that type's moduleset
	if t := strings.TrimSpace(r.URL.Query().Get("type")); t != "" && t != configurator.TypeDB {
		if !configurator.IsType(t) {
			http.Error(w, fmt.Sprintf(`{"error":"unknown configurator type %q"}`, t), http.StatusBadRequest)
			return
		}
		content := mycluster.Configurator.TypeTagContent(t, tagName)
		if content == "" {
			http.Error(w, fmt.Sprintf(`{"error":"tag %q of %s writes no file (a DDL tag sets the tables of a CDC destination)"}`, tagName, t), http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"tag": tagName, "type": t, "content": content})
		return
	}

	// Extract the tag's cnf content from the compliance module.
	// GetTagMyCnf matches by filter (fset_name) or by variable name (var_name)
	// to find the right cnf file content for this tag.
	content := mycluster.Configurator.GetTagMyCnf(tagName)
	if content == "" {
		http.Error(w, fmt.Sprintf(`{"error":"No config content found for tag %q"}`, tagName), http.StatusNotFound)
		return
	}

	type tagContentResponse struct {
		Tag     string                      `json:"tag"`
		Content string                      `json:"content"`
		DocHelp *configurator.DocHelpResult `json:"doc_help,omitempty"`
	}

	resp := tagContentResponse{
		Tag:     tagName,
		Content: content,
	}

	// Add doc help links for all users from the singleton DocHelp on the
	// Configurator. The JSON is parsed once at cluster init and reused for
	// all requests — no per-request I/O or allocation.
	if content != "" {
		varNames := configurator.ParseVariableNamesFromCnf(content)
		matched, unknown := mycluster.Configurator.DocHelp.LookupVariables(varNames)
		resp.DocHelp = &configurator.DocHelpResult{
			Tag:              tagName,
			Variables:        matched,
			UnknownVariables: unknown,
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// handlerMuxLog handles the retrieval of logs for a given cluster.
// @Summary Retrieve logs for a specific cluster
// @Description This endpoint retrieves the logs for the specified cluster.
// @Tags ClusterTopology
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {array} string "List of logs"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Internal Server Error"
// @Router /api/clusters/{clusterName}/topology/logs [get]
func (repman *ReplicationManager) handlerMuxLog(w http.ResponseWriter, r *http.Request) {
	var clusterlogs []string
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

	// (?i) = case-insensitive
	pattern := fmt.Sprintf(`(?i)(^|[^A-Za-z0-9_\-])%s([^A-Za-z0-9_\-]|$)`, regexp.QuoteMeta(strings.TrimSpace(vars["clusterName"])))
	re := regexp.MustCompile(pattern)

	for _, slog := range repman.tlog.Buffer {
		if re.MatchString(slog) {
			clusterlogs = append(clusterlogs, slog)
		}
	}
	e := json.NewEncoder(w)
	e.SetIndent("", "\t")
	err := e.Encode(clusterlogs)
	if err != nil {
		http.Error(w, "Encoding error", http.StatusInternalServerError)
		return
	}
}

// handlerMuxWebLog handles the retrieval of cluster logs by type.
//
// Plain requests return the in-memory ring buffer for the given type (or all
// types). Adding ?since= and/or ?until= (RFC3339) switches "general"/"task"
// to a bounded scan of on-disk log history instead — see
// doc/implementation/utils/s18log/LOG_HISTORY_READER.md — additionally
// filterable by ?level=, ?module=, ?text=, ?limit=. Other log types
// (security, workload, ddl, schema, variable-change, sysbench) aren't
// history-backed: their loggers write to separate files without the
// cluster/module tags needed to reconstruct entries, so a since/until on
// those (or with no logType at all) is a 400, not a silently-empty result.
//
// @Summary Retrieve cluster logs by type
// @Description Returns cluster logs for the specified type (in-memory buffer), or — for general/task with ?since=/?until= — a bounded scan of on-disk log history. Available types: general, task, security, workload, ddl, schema, variable-change, sysbench. Without logType returns all logs.
// @Tags ClusterTopology
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param logType path string false "Log type: general, task, security, workload, ddl, schema, variable-change, sysbench"
// @Param since query string false "RFC3339 lower time bound; presence switches general/task to on-disk history"
// @Param until query string false "RFC3339 upper time bound; presence switches general/task to on-disk history"
// @Param level query string false "History mode only: comma-separated level buckets ERR,WARN,INFO,DBG"
// @Param module query string false "History mode only: comma-separated module tags, e.g. sql,proxy"
// @Param text query string false "History mode only: substring filter on message text"
// @Param limit query int false "History mode only: max lines returned (server-clamped)"
// @Success 200 {object} map[string]interface{} "Log data"
// @Failure 400 {string} string "logType has no on-disk history"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found"
// @Router /api/clusters/{clusterName}/topology/logs/{logType} [get]
// @Router /api/clusters/{clusterName}/topology/http-logs [get]
// @Router /api/clusters/{clusterName}/topology/http-logs/{logType} [get]
// @Deprecated Use /topology/logs/{logType} instead of /topology/http-logs/{logType}
func (repman *ReplicationManager) handlerMuxWebLog(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)

	cl := repman.getClusterByName(vars["clusterName"])
	if cl == nil {
		http.Error(w, "Cluster Not Found", http.StatusInternalServerError)
		return
	}

	if valid, _ := repman.IsValidClusterACL(r, cl); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}

	logType, hasLogType := vars["logType"]

	var logs any
	if isLogHistoryRequest(r) {
		if !hasLogType || (logType != "general" && logType != "task") {
			http.Error(w, "log history requires logType=general or logType=task", http.StatusBadRequest)
			return
		}
		msgs, truncated, ok := repman.serveLogHistory(w, r, cl.Name, logType)
		if !ok {
			return
		}
		logs = &s18log.HttpLog{Buffer: msgs, Len: len(msgs), Truncated: truncated}
	} else if hasLogType {
		logs = cl.GetWebLogsByType(logType)
	} else {
		logs = cl.GetAllWebLogs()
	}

	e := json.NewEncoder(w)
	e.SetIndent("", "\t")
	err := e.Encode(logs)
	if err != nil {
		http.Error(w, "Encoding error", http.StatusInternalServerError)
		return
	}
}

// handlerMuxCrashes handles the retrieval of crashes for a given cluster.
// @Summary Retrieve crashes for a specific cluster
// @Description This endpoint retrieves the crashes for the specified cluster.
// @Tags Cluster
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {array} string "List of crashes"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found"
// @Router /api/clusters/{clusterName}/topology/crashes [get]
func (repman *ReplicationManager) handlerMuxCrashes(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		e := json.NewEncoder(w)
		e.SetIndent("", "\t")
		err := e.Encode(mycluster.GetCrashes())
		if err != nil {
			log.Println("Error encoding JSON: ", err)
			http.Error(w, "Encoding error", http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", http.StatusInternalServerError)
		return
	}
}

// handlerMuxOneTest handles the execution of a specific test for a given cluster.
// @Summary Run a specific test for a given cluster
// @Description This endpoint runs a specific test for the specified cluster.
// @Tags ClusterTest
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param testName path string true "Test Name"
// @Param provision formData string false "Provision the cluster before running the test"
// @Param unprovision formData string false "Unprovision the cluster after running the test"
// @Success 200 {object} cluster.Test "Test result"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found"
// @Router /api/clusters/{clusterName}/tests/actions/run/{testName} [post]
func (repman *ReplicationManager) handlerMuxOneTest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		r.ParseForm() // Parses the request body
		if r.Form.Get("provision") == "true" {
			mycluster.SetTestStartCluster(true)
		}
		if r.Form.Get("unprovision") == "true" {
			mycluster.SetTestStopCluster(true)
		}

		res := repman.RunAllTests(mycluster, vars["testName"], "")
		e := json.NewEncoder(w)
		e.SetIndent("", "\t")

		if len(res) > 0 {
			err := e.Encode(res[0])
			if err != nil {
				mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API Error encoding JSON: %v", err)
				http.Error(w, "Encoding error", http.StatusInternalServerError)
				mycluster.SetTestStartCluster(false)
				mycluster.SetTestStopCluster(false)
				return
			}
		} else {
			var test cluster.Test
			test.Result = "FAIL"
			test.Name = vars["testName"]
			err := e.Encode(test)
			if err != nil {
				mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API Error encoding JSON: %v", err)
				http.Error(w, "Encoding error", http.StatusInternalServerError)
				mycluster.SetTestStartCluster(false)
				mycluster.SetTestStopCluster(false)
				return
			}

		}
	} else {
		http.Error(w, "Cluster Not Found", http.StatusInternalServerError)
		mycluster.SetTestStartCluster(false)
		mycluster.SetTestStopCluster(false)
		return
	}
	mycluster.SetTestStartCluster(false)
	mycluster.SetTestStopCluster(false)
}

// handlerMuxTests handles the execution of all tests for a given cluster.
// @Summary Run all tests for a given cluster
// @Description This endpoint runs all tests for the specified cluster.
// @Tags ClusterTest
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {array} cluster.Test "List of test results"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found"
// @Router /api/clusters/{clusterName}/tests/actions/run/all [post]
func (repman *ReplicationManager) handlerMuxTests(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		res := repman.RunAllTests(mycluster, "ALL", "")
		e := json.NewEncoder(w)
		e.SetIndent("", "\t")
		err := e.Encode(res)
		if err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API Error encoding JSON: %v", err)
			http.Error(w, "Encoding error", http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", http.StatusInternalServerError)
		return
	}
}

// handlerMuxSettingsReload handles the reloading of cluster settings.
// @Summary Reload cluster settings
// @Description This endpoint reloads the settings for the specified cluster.
// @Tags ClusterSettings
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Successfully reloaded settings"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found"
// @Router /api/clusters/{clusterName}/settings/actions/reload [post]
func (repman *ReplicationManager) handlerMuxSettingsReload(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		prevGW := mycluster.Conf.Cloud18GatewayService
		if err := repman.ReloadLiveClusterConfig(mycluster, vars["clusterName"]); err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Reload error: %v", err)
			http.Error(w, "Reload error: "+err.Error(), http.StatusInternalServerError)
			return
		}
		repman.RecomputeGatewayConflicts(vars["clusterName"], prevGW)
	} else {
		http.Error(w, "Cluster Not Found", http.StatusInternalServerError)
		return
	}

}

// handlerMuxAcceptCompliance accepts a pending compliance update for a cluster: every type, or the
// one type of the path.
// @Summary Accept a pending configurator moduleset
// @Description Accepts the new moduleset (the back office's pull copy, or the one a binary upgrade carries) of every configurator type waiting for its accept (WARN0168), or of the one type given (db, proxy, postgres, php, manticore, clickhouse, elasticsearch, kafka, valkey, memcached, rabbitmq). WARN0168 stays open while another type waits.
// @Tags ClusterSettings
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "compliance update accepted"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "Cluster Not Found"
// @Failure 409 {string} string "No pending compliance update"
// @Failure 500 {string} string "Accept failed"
// @Param type path string false "Configurator type (the accept-compliance/{type} route)"
// @Router /api/clusters/{clusterName}/settings/actions/accept-compliance [post]
// @Router /api/clusters/{clusterName}/settings/actions/accept-compliance/{type} [post]
func (repman *ReplicationManager) handlerMuxAcceptCompliance(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "Cluster Not Found", http.StatusNotFound)
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}
	var types []string
	if t := vars["type"]; t != "" {
		m := mycluster.Configurator.Module(t)
		if m == nil || m.PendingCRC == 0 {
			http.Error(w, `{"error":"No pending compliance update for this type"}`, http.StatusConflict)
			return
		}
		types = []string{t}
	} else if !mycluster.Configurator.HasPendingComplianceUpdate() {
		http.Error(w, `{"error":"No pending compliance update"}`, http.StatusConflict)
		return
	}
	if err := mycluster.AcceptComplianceUpdate(types...); err != nil {
		errJSON, _ := json.Marshal(map[string]string{"error": err.Error()})
		http.Error(w, string(errJSON), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status":"compliance update accepted"}`))
}

// handlerMuxClusterGitPush forces the server-level config-repo push NOW (the
// outbound git sync that normally only fires dirty-gated in the config-sync loop).
// It runs the real push path (PushAllConfigsToGit), which self-heals a corrupt
// pack (reclone + retry) on its own. Serialized with the sync worker via the git
// lock. Server-level (one repo, all clusters); routed per-cluster for ACL.
// @Summary Force the config-repo push to git now
// @Description Triggers the server-level config git push immediately instead of waiting for the dirty-gated config-sync loop. Runs the real push path, which self-heals a corrupt pack (reclone + retry). Server-level (one repo, all clusters); routed per-cluster for ACL. Requires GrantClusterSettings.
// @Tags ClusterSettings
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "config pushed to git"
// @Failure 403 {string} string "No valid ACL"
// @Failure 409 {string} string "git config sync not configured"
// @Failure 500 {string} string "Internal Server Error"
// @Router /api/clusters/{clusterName}/settings/actions/git-push [post]
func (repman *ReplicationManager) handlerMuxClusterGitPush(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "Cluster Not Found", http.StatusNotFound)
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}
	if repman.ConfigManager == nil || repman.Conf.GitUrl == "" {
		http.Error(w, `{"error":"git config sync not configured (git-url empty)"}`, http.StatusConflict)
		return
	}
	var err error
	repman.ConfigManager.WithGitLock(func() {
		err = repman.ConfigManager.PushAllConfigsToGit(repman.Conf, repman.ClusterList)
	})
	if err != nil {
		errJSON, _ := json.Marshal(map[string]string{"error": err.Error()})
		http.Error(w, string(errJSON), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status":"config pushed to git"}`))
}

// handlerMuxClusterGitRepair forces the explicit self-heal: refresh git metadata
// (reclone, which re-inits the local .git from the remote and sheds corrupt/
// dangling objects) then push a clean pack. Use when the config-repo push is stuck
// (e.g. after a gitlab failover emptied the remote and pushes fail the remote's
// receive fsck). Serialized with the sync worker via the git lock.
// @Summary Repair a stuck config-repo git sync and push
// @Description Explicit self-heal: refresh git metadata (reclone re-inits the local .git from the remote, shedding corrupt/dangling objects) then push a clean pack. Use when the config-repo push is stuck (e.g. after a gitlab failover emptied the remote and pushes fail the remote receive fsck). Server-level; routed per-cluster for ACL. Requires GrantClusterSettings.
// @Tags ClusterSettings
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "git repaired and pushed"
// @Failure 403 {string} string "No valid ACL"
// @Failure 409 {string} string "git config sync not configured"
// @Failure 500 {string} string "Internal Server Error"
// @Router /api/clusters/{clusterName}/settings/actions/git-repair [post]
func (repman *ReplicationManager) handlerMuxClusterGitRepair(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "Cluster Not Found", http.StatusNotFound)
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}
	if repman.ConfigManager == nil || repman.Conf.GitUrl == "" {
		http.Error(w, `{"error":"git config sync not configured (git-url empty)"}`, http.StatusConflict)
		return
	}
	var err error
	repman.ConfigManager.WithGitLock(func() {
		err = repman.ConfigManager.RepairAndPush(repman.Conf, repman.ClusterList)
	})
	if err != nil {
		errJSON, _ := json.Marshal(map[string]string{"error": err.Error()})
		http.Error(w, string(errJSON), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status":"git repaired and pushed"}`))
}

// handlerMuxComplianceDiff returns a structured diff between the previous
// (.old) and current accepted compliance, showing added/removed/modified tags.
func (repman *ReplicationManager) handlerMuxComplianceDiff(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "Cluster Not Found", http.StatusNotFound)
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}

	result := mycluster.Configurator.ComplianceDiff()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

// handlerMuxServerAdd handles the addition of a server to a given cluster.
// @Summary Add a server to a specific cluster
// @Description This endpoint adds a server to the specified cluster.
// @Tags ClusterMonitor
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param host path string true "Host"
// @Param port path string true "Port"
// @Param type path string false "Type"
// @Param tag path string false "Tag"
// @Success 200 {string} string "Monitor added"
// @Failure 403 {string} string "No valid ACL"
// @Failure 409 {string} string "Error adding new monitor"
// @Failure 500 {string} string "Cluster Not Found"
// @Router /api/clusters/{clusterName}/actions/addserver/{host}/{port}/{type}/{tag} [post]
// @Router /api/clusters/{clusterName}/actions/addserver/{host}/{port}/{type} [post]
// @Router /api/clusters/{clusterName}/actions/addserver/{host}/{port} [post]
func (repman *ReplicationManager) handlerMuxServerAdd(w http.ResponseWriter, r *http.Request) {
	defer repman.LogPanicToFile()

	var err error
	var updateImg bool
	var repopath, repoimg string
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Content-Type", "application/json")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			w.WriteHeader(403)
			w.Write([]byte(`{"msg":"No valid ACL"}`))
			return
		}
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Rest API receive new %s monitor to be added %s", vars["type"], vars["host"]+":"+vars["port"])
		var srvtype, host, port, tag, template string
		srvtype = vars["type"]
		host = strings.TrimSpace(vars["host"])
		port = strings.TrimSpace(vars["port"])
		tag = strings.TrimSpace(vars["tag"])

		if srvtype == "" {
			if port == "0" || port == "" {
				port = "3306"
			}
			err = mycluster.AddSeededServer(host + ":" + port)
		} else if srvtype == "app" {
			// Add app monitor
			if host == "" {
				http.Error(w, "Host is required for app monitor", http.StatusBadRequest)
				return
			}

			if port == "" || port == "0" {
				http.Error(w, "Port is required for app monitor", http.StatusBadRequest)
				return
			}

			portNumber, convErr := strconv.Atoi(port)
			if convErr != nil || portNumber < 1 || portNumber > 65535 {
				http.Error(w, "Port must be between 1 and 65535", http.StatusBadRequest)
				return
			}

			var formData DockerRegistryLoginForm
			if r.Body != nil {
				decoder := json.NewDecoder(r.Body)
				err = decoder.Decode(&formData)
				if err != nil {
					mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error decoding JSON: %s", err.Error())
					w.WriteHeader(400)
					w.Write([]byte(`{"msg":"Error decoding JSON: ` + err.Error() + `"}`))
					return
				}

				if formData.IsPrivate {
					formData.URL = strings.TrimSpace(formData.URL)
					formData.Username = strings.TrimSpace(formData.Username)
					if formData.URL == "" {
						http.Error(w, "Registry URL is required for private registry", http.StatusBadRequest)
						return
					}
					if formData.Password == "" {
						http.Error(w, "Registry credential is required for private registry", http.StatusBadRequest)
						return
					}

					err := mycluster.AddDockerPrivateRegistryCredentials(formData.URL, formData.Username, formData.Password, formData.Update)
					if err != nil {
						// Only warn don't exit if error is not nil
						mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Error adding Docker private registry credentials: %s", err.Error())
					}
				}

				if formData.Template != "" {
					template = strings.TrimSpace(formData.Template)
				}
			}

			if tag == "" && template == "" && !formData.MonitorOnly {
				http.Error(w, "Docker image or template is required for app monitor (or monitorOnly for a service that runs elsewhere)", http.StatusBadRequest)
				return
			}
			err = mycluster.AddSeededApp(host, port, tag, template, formData.MonitorOnly)
		} else {
			repopath = repman.GetDockerRepoPath(srvtype)

			if repman.MonitorType[srvtype] == "proxy" {
				// update image if tag is not empty
				if tag != "" {
					updateImg = true

					// check if repository list is exists
					repoimg = repman.GetDockerRepoImage(srvtype, tag)

					if repoimg == "" && repopath == "" {
						mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Repository path not found for proxy %s. Skipping proxy image update", srvtype)
						updateImg = false
					} else if repopath != "" {
						mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Repository image with tag %s not found for proxy %s. Changing to the latest tag.", tag, srvtype)
						repoimg = repopath + ":latest"
					}

					// update image
					if updateImg {
						switch srvtype {
						case config.ConstProxyHaproxy:
							mycluster.Conf.ProvProxHaproxyImg = repoimg
						case config.ConstProxySqlproxy:
							mycluster.Conf.ProvProxProxysqlImg = repoimg
						case config.ConstProxyMaxscale:
							mycluster.Conf.ProvProxMaxscaleImg = repoimg
						case config.ConstProxySphinx:
							mycluster.Conf.ProvSphinxImg = repoimg
						}
					}
				}
				err = mycluster.AddSeededProxy(srvtype, host, port, "", "")
			} else if repman.MonitorType[srvtype] == "database" {
				// Check if new database repo is different with current repo
				oldrepopath := strings.Split(mycluster.Conf.ProvDbImg, ":")[0]
				if oldrepopath != repopath {
					updateImg = true

					// if no tag, use the latest version
					if tag == "" {
						tag = "latest"
					}
				}

				if tag != "" {
					updateImg = true
					repoimg = repman.GetDockerRepoImage(srvtype, tag)

					if repoimg == "" && repopath == "" {
						mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Repository path not found for database %s. Skipping database image update", srvtype)
						updateImg = false
					} else if repopath != "" {
						mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Repository image with tag %s not found for database %s. Changing to the latest tag.", tag, srvtype)
						repoimg = repopath + ":latest"
					}
				}

				if port == "0" || port == "" {
					port = "3306"
					if srvtype == "postgresql" {
						port = "5432"
					}
				}

				// update image
				if updateImg {
					switch srvtype {
					case "mariadb":
						mycluster.Conf.ProvDbImg = repoimg
					case "percona":
						mycluster.Conf.ProvDbImg = repoimg
					case "mysql":
						mycluster.Conf.ProvDbImg = repoimg
					}
				}
				err = mycluster.AddSeededServer(seededServerHost(srvtype, host, port))
			}
		}

		// This will only return duplicate error
		if err != nil {
			errStr := fmt.Sprintf("Error adding new %s monitor of %s: %s", srvtype, host+":"+port, err.Error())
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, errStr)
			w.WriteHeader(409)
			w.Write([]byte(`{"msg":"` + errStr + `"}`))
			return
		} else {
			w.WriteHeader(200)
			w.Write([]byte(`{"msg":"Monitor added"}`))
			return
		}
	} else {
		w.WriteHeader(500)
		w.Write([]byte(`{"msg":"Cluster Not Found"}`))
		return
	}

}

// handlerMuxServerDrop handles the HTTP request to drop a server monitor from a cluster.
//
// @Summary Drop a server monitor from a cluster
// @Description This endpoint allows dropping a server monitor or proxy monitor from a specified cluster.
// @Tags ClusterMonitor
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param type path string false "Monitor Type (proxy or database)"
// @Param host path string true "Host"
// @Param port path string true "Port"
// @Success 200 {string} string "Monitor dropped successfully"
// @Failure 400 {string} string "Unknown monitor type"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "No such server, proxy or app in the cluster"
// @Failure 409 {string} string "The server list is set in the system configuration: nothing removed"
// @Failure 500 {string} string "Cluster Not Found, or the removal failed"
// @Router /api/clusters/{clusterName}/actions/dropserver/{host}/{port}/{type} [post]
// @Router /api/clusters/{clusterName}/actions/dropserver/{host}/{port} [post]
func (repman *ReplicationManager) handlerMuxServerDrop(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Rest API receive drop %s monitor command for %s", vars["type"], vars["host"]+":"+vars["port"])
		var err error
		if vars["type"] == "" {
			err = mycluster.RemoveServerMonitor(vars["host"], vars["port"])
		} else {
			if mycluster.MonitorType[vars["type"]] == "app" {
				err = mycluster.RemoveAppMonitor(vars["host"], vars["port"])
			} else if mycluster.MonitorType[vars["type"]] == "proxy" {
				err = mycluster.RemoveProxyMonitor(vars["type"], vars["host"], vars["port"])
			} else if mycluster.MonitorType[vars["type"]] == "database" {
				err = mycluster.RemoveServerMonitor(vars["host"], vars["port"])
			} else {
				http.Error(w, "Unknown monitor type "+vars["type"], http.StatusBadRequest)
				return
			}
		}
		if err != nil {
			writeServerDropError(w, mycluster, err)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", http.StatusInternalServerError)
		return
	}

}

// writeServerDropError answers a refused or failed server removal: 409 when the server list is
// set in the system config (nothing was removed), 404 when the server is not in the cluster,
// 500 for any other failure.
func writeServerDropError(w http.ResponseWriter, mycluster *cluster.Cluster, err error) {
	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error removing a monitor: %s", err)
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, cluster.ErrServerListImmutable):
		code = http.StatusConflict
	case errors.Is(err, cluster.ErrServerNotFound):
		code = http.StatusNotFound
	}
	http.Error(w, err.Error(), code)
}

// handlerMuxServerDropByName handles the HTTP request to drop a server monitor from a cluster by its name.
// @Summary Drop a server monitor from a cluster by name
// @Description This endpoint allows dropping a server monitor or proxy monitor from a specified cluster.
// @Tags ClusterMonitor
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Monitor Server ID"
// @Success 200 {string} string "Monitor dropped successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "No such server in the cluster"
// @Failure 409 {string} string "The server list is set in the system configuration: nothing removed"
// @Failure 500 {string} string "Cluster Not Found"
// @Router /api/clusters/{clusterName}/actions/dropserver/{serverName} [post]
func (repman *ReplicationManager) handlerMuxServerDropByName(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		if vars["serverName"] == "" {
			http.Error(w, "No server name provided", http.StatusBadRequest)
			return
		}

		node := mycluster.GetServerFromName(vars["serverName"])
		prx := mycluster.GetProxyFromName(vars["serverName"])
		if node == nil && prx == nil {
			http.Error(w, "No server found with name "+vars["serverName"], http.StatusBadRequest)
			return
		}

		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Rest API receive drop %s monitor command for %s", vars["type"], vars["host"]+":"+vars["port"])
		if node != nil {
			if err := mycluster.RemoveServerMonitor(node.Host, node.Port); err != nil {
				writeServerDropError(w, mycluster, err)
				return
			}
		} else if prx != nil {
			if err := mycluster.RemoveProxyMonitor(prx.GetType(), prx.GetHost(), prx.GetPort()); err != nil {
				writeServerDropError(w, mycluster, err)
				return
			}
		}
	} else {
		http.Error(w, "Cluster Not Found", http.StatusInternalServerError)
		return
	}

}

// handlerMuxClusterStatus handles the HTTP request to retrieve the status of a specified cluster.
// @Summary Retrieve status of a cluster
// @Description This endpoint retrieves the status of a specified cluster and returns it in JSON format.
// @Tags Cluster
// @Produce json
// @Param clusterName path string true "Cluster Name"
// @Success 200 {object} map[string]string "Cluster status"
// @Failure 400 {string} string "No cluster found"
// @Router /api/clusters/{clusterName}/status [get]
func (repman *ReplicationManager) handlerMuxClusterStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		w.WriteHeader(http.StatusOK)
		w.Header().Set("Content-Type", "application/json")
		if mycluster.GetStatus() {
			io.WriteString(w, `{"alive": "running"}`)
		} else {
			io.WriteString(w, `{"alive": "errors"}`)
		}
	} else {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, "No cluster found:"+vars["clusterName"])
	}
}

// handlerMuxClusterMasterPhysicalBackup handles the physical backup process for the master of a given cluster.
// @Summary Perform a physical backup for the master of a specific cluster
// @Description This endpoint triggers a physical backup for the master of the specified cluster.
// @Tags ClusterBackup
// @Accept json
// @Produce json
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Successfully triggered physical backup"
// @Failure 403 {string} string "No valid ACL"
// @Failure 400 {string} string "No cluster found"
// @Router /api/clusters/{clusterName}/actions/master-physical-backup [post]
func (repman *ReplicationManager) handlerMuxClusterMasterPhysicalBackup(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusOK)
		mycluster.GetMaster().JobBackupPhysical()
	} else {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, "No cluster found:"+vars["clusterName"])
	}
}

// handlerMuxClusterOptimize handles the optimization process for a given cluster.
// @Summary Optimize a specific cluster
// @Description This endpoint triggers the optimization process for the specified cluster.
// @Tags ClusterActions
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Successfully triggered optimization"
// @Failure 403 {string} string "No valid ACL"
// @Failure 400 {string} string "No cluster found"
// @Router /api/clusters/{clusterName}/actions/optimize [post]
func (repman *ReplicationManager) handlerMuxClusterOptimize(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusOK)
		mycluster.RollingOptimize()
	} else {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, "No cluster found:"+vars["clusterName"])
	}
}

// handlerMuxClusterSysbench handles the execution of sysbench for a given cluster.
// @Summary Run sysbench for a specific cluster
// @Description This endpoint runs sysbench for the specified cluster. Each sysbench command reads the settings when it starts: a setting changed while a command runs (sysbench-time during a run) applies to the next command, not to the running one. The stop action ends a run.
// @Tags ClusterTest
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param test query string false "Sysbench test (sysbench-test)"
// @Param time query string false "Duration in seconds (sysbench-time)"
// @Param threads query string false "Number of threads, 0 = scale from 1 to 2×cores (sysbench-threads)"
// @Param tables query string false "Number of tables (sysbench-tables)"
// @Param steps query string false "all (default: prepare then run), prepare (load the tables only), run (the test on the tables there, nothing dropped or loaded)"
// @Success 200 {string} string "Successfully triggered sysbench"
// @Failure 400 {string} string "Unknown test or invalid number: nothing is changed or started"
// @Failure 403 {string} string "No valid ACL"
// @Failure 409 {string} string "No proxy configured"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/sysbench [post]
func (repman *ReplicationManager) handlerMuxClusterSysbench(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		if proxies := mycluster.GetProxies(); (len(proxies) == 0 || proxies[0] == nil) && mycluster.GetMaster() == nil {
			// without proxy the benchmark goes to the master (getFirstProxy)
			http.Error(w, "No proxy configured and no master", http.StatusConflict)
			return
		}
		q := r.URL.Query()
		prepare, run, err := cluster.SysbenchSteps(q.Get("steps"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if q.Get("threads") == "0" && !(prepare && run) {
			http.Error(w, "threads=0 (the scale from 1 to 2×cores) prepares and runs: steps all only", http.StatusBadRequest)
			return
		}
		if err := mycluster.SetSysbenchRunParams(q.Get("test"), q.Get("time"), q.Get("threads"), q.Get("tables")); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if q.Get("threads") == "0" {
			// threads=0 means scale from 1 to 2×cores
			go mycluster.RunSysbenchScaleThreads()
		} else {
			go mycluster.RunSysbenchSteps(prepare, run)
		}
	}
}

func (repman *ReplicationManager) handlerMuxClusterSysbenchCleanup(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		if proxies := mycluster.GetProxies(); (len(proxies) == 0 || proxies[0] == nil) && mycluster.GetMaster() == nil {
			// without proxy the benchmark goes to the master (getFirstProxy)
			http.Error(w, "No proxy configured and no master", http.StatusConflict)
			return
		}
		if err := mycluster.SetSysbenchRunParams(r.URL.Query().Get("test"), "", "", r.URL.Query().Get("tables")); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		go mycluster.CleanupBench()
		w.WriteHeader(http.StatusOK)
	} else {
		http.Error(w, "No cluster found:"+vars["clusterName"], http.StatusNotFound)
	}
}

// handlerMuxClusterSysbenchStop stops the running benchmark of a cluster.
// @Summary Stop the running sysbench of a specific cluster
// @Description Kills the running sysbench command and starts no further step of the benchmark (prepare, run, next thread count). A stop is not a failure (no WARN0270). The tables stay: the cleanup action drops them.
// @Tags ClusterTest
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Sysbench stopped"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "No cluster found"
// @Failure 409 {string} string "No sysbench running"
// @Router /api/clusters/{clusterName}/actions/sysbench-stop [post]
func (repman *ReplicationManager) handlerMuxClusterSysbenchStop(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "No cluster found:"+vars["clusterName"], http.StatusNotFound)
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}
	if !mycluster.StopSysbench() {
		http.Error(w, "No sysbench running", http.StatusConflict)
		return
	}
	io.WriteString(w, "Sysbench stopped")
}

// handlerMuxClusterApplyDynamicConfig handles the application of dynamic configuration for a given cluster.
// @Summary Apply dynamic configuration for a specific cluster
// @Description This endpoint applies dynamic configuration for the specified cluster.
// @Tags ClusterTags
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Successfully applied dynamic configuration"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/settings/actions/apply-dynamic-config [post]
func (repman *ReplicationManager) handlerMuxClusterApplyDynamicConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		go mycluster.SetDBDynamicConfig()
	}
}

// handlerMuxClusterReloadCertificates handles the reloading of client certificates for a given cluster.
// @Summary Reload client certificates for a specific cluster
// @Description This endpoint reloads the client certificates for the specified cluster.
// @Tags ClusterSettings
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Successfully reloaded client certificates"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/settings/actions/certificates-reload [post]
func (repman *ReplicationManager) handlerMuxClusterReloadCertificates(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		go mycluster.ReloadCertificates()
	}
}

// handlerMuxClusterWaitDatabases handles the waiting for databases to be ready for a given cluster.
// @Summary Wait for databases to be ready for a specific cluster
// @Description This endpoint waits for the databases to be ready for the specified cluster.
// @Tags Cluster
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Databases are ready"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/waitdatabases [post]
func (repman *ReplicationManager) handlerMuxClusterWaitDatabases(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		err := mycluster.WaitDatabaseCanConn()
		if err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
	}
}

// handlerMuxCluster handles the HTTP request to retrieve the details of a specified cluster.
// @Summary Retrieve details of a cluster
// @Description This endpoint retrieves the details of a specified cluster and returns it in JSON format.
// @Tags Cluster
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {object} map[string]interface{} "Cluster runtime state (dynamic)"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName} [get]
// buildClusterAPIPayload serialises mycluster into the JSON payload returned by
// GET /api/clusters/{clusterName}. It replaces the clusterS3Providers field
// with a safely-snapshotted copy (acquired under the grouped s3Providers state lock) so
// concurrent CRUD mutations cannot produce a racy or inconsistent response.
func buildClusterAPIPayload(mycluster *cluster.Cluster) ([]byte, error) {
	// The cluster without its live servers, proxies and apps, its configuration from the
	// locked wire snapshot and its API users from the published map (MarshalForWire, shared
	// with the cluster list).
	cl, err := mycluster.MarshalForWire()
	if err != nil {
		return nil, fmt.Errorf("marshal cluster: %w", err)
	}

	cl, err = mycluster.Conf.MaskSecretsJSON(cl, "config.")
	if err != nil {
		return nil, fmt.Errorf("mask secrets: %w", err)
	}
	// the cluster settings set in the system config (#2268), with their value there, secrets
	// masked: the GUI shows a rollback lock, a change through the API lasts until the restart
	cl, err = sjson.SetBytes(cl, "immutableSettings", mycluster.Conf.ImmuableFlagValues())
	if err != nil {
		return nil, fmt.Errorf("immutable settings: %w", err)
	}

	// the cluster's orchestrator for the GUI: the traits that gate its actions on the server (the
	// host actions, HasHost) and the cluster settings its [orchestrator.<name>] block sets, which
	// the cluster settings API refuses (shown locked, changed in the block). The resolved type and
	// the block's name are config.provOrchestrator and config.provOrchestratorName.
	cl, err = sjson.SetBytes(cl, "orchestratorTraits", mycluster.Orchestrator().Traits())
	if err != nil {
		return nil, fmt.Errorf("orchestrator traits: %w", err)
	}
	cl, err = sjson.SetBytes(cl, "orchestratorBlockSettings", mycluster.Conf.OrchestratorBlockKeys())
	if err != nil {
		return nil, fmt.Errorf("orchestrator block settings: %w", err)
	}

	// Reduce the content of the cluster object: "apps", "servers" and "proxies" are the
	// empty placeholders of MarshalForWire, "config.apps" the cleared (nil) Apps of the
	// wire snapshot, which config.Config's `json:"apps"` tag would emit as null.
	cl, _ = sjson.DeleteBytes(cl, "apps")
	cl, _ = sjson.DeleteBytes(cl, "config.apps")
	cl, _ = sjson.DeleteBytes(cl, "servers")
	cl, _ = sjson.DeleteBytes(cl, "proxies")

	// Overwrite clusterS3Providers with a safe snapshot acquired under the mutex
	// to prevent races with concurrent CRUD mutations (AddS3Provider, etc.).
	s3snap := mycluster.GetS3ProvidersSnapshot()
	s3JSON, merr := json.Marshal(s3snap)
	if merr != nil {
		return nil, fmt.Errorf("marshal clusterS3Providers snapshot: %w", merr)
	}
	cl, err = sjson.SetRawBytes(cl, "clusterS3Providers", s3JSON)
	if err != nil {
		return nil, fmt.Errorf("set clusterS3Providers snapshot: %w", err)
	}

	return cl, nil
}

func (repman *ReplicationManager) handlerMuxCluster(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		cl, err := buildClusterAPIPayload(mycluster)
		if err != nil {
			http.Error(w, "Error Marshal", http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.Write(cl)
	} else {

		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}

}

// handlerMuxClusterSettings handles the retrieval of settings for a given cluster.
// @Summary Retrieve settings for a specific cluster
// @Description This endpoint retrieves the settings for the specified cluster.
// @Tags ClusterSettings
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {object} map[string]interface{} "Cluster settings (dynamic)"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/settings [get]
func (repman *ReplicationManager) handlerMuxClusterSettings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		e := json.NewEncoder(w)
		e.SetIndent("", "\t")
		err := e.Encode(*mycluster.Conf)
		if err != nil {
			http.Error(w, "Encoding error in settings", http.StatusInternalServerError)
			return
		}
	} else {

		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}

}

// handlerMuxClusterPlugins returns the list of active log-tailer plugins for
// the cluster together with their current resolved config and enabled state.
//
// @Summary  List active log-tailer plugins for a cluster
// @Tags     ClusterSettings
// @Produce  json
// @Param    clusterName path string true "Cluster Name"
// @Success  200 {array}  object
// @Router   /api/clusters/{clusterName}/plugins [get]
func (repman *ReplicationManager) handlerMuxClusterPlugins(w http.ResponseWriter, r *http.Request) {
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

	type PluginInfo struct {
		Name     string                    `json:"name"`
		Enabled  bool                      `json:"enabled"`
		Config   map[string]string         `json:"config"`
		Manifest *logplugin.PluginManifest `json:"manifest,omitempty"`
	}

	plugins := mycluster.PluginRegistry().All()
	result := make([]PluginInfo, 0, len(plugins))
	for _, p := range plugins {
		var cfg map[string]string
		if mycluster.Conf.PluginConfig != nil {
			cfg = mycluster.Conf.PluginConfig[p.Name()]
		}
		if cfg == nil {
			cfg = map[string]string{}
		}
		enabled := mycluster.Conf.LogPlugin
		if v, ok := cfg["enabled"]; ok {
			enabled = v != "false"
		}
		info := PluginInfo{
			Name:    p.Name(),
			Enabled: enabled,
			Config:  cfg,
		}
		if mp, ok := p.(logplugin.LogPluginWithManifest); ok {
			info.Manifest = mp.Manifest()
		}
		result = append(result, info)
	}

	e := json.NewEncoder(w)
	e.SetIndent("", "\t")
	if err := e.Encode(result); err != nil {
		http.Error(w, "Encoding error", http.StatusInternalServerError)
	}
}

// handlerMuxClusterPluginsReload forces a rescan of the cluster's plugin directory
// and reloads the global registry.  Useful after deploying new plugin binaries
// without restarting the server or triggering a topology reset.
//
// @Summary  Reload external log plugins for a cluster
// @Tags     ClusterSettings
// @Param    clusterName path string true "Cluster Name"
// @Success  200
// @Router   /api/clusters/{clusterName}/plugins/reload [post]
func (repman *ReplicationManager) handlerMuxClusterPluginsReload(w http.ResponseWriter, r *http.Request) {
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
	mycluster.ReloadLogPlugins()
	w.WriteHeader(http.StatusOK)
}

// handlerMuxClusterSendVaultToken sends the Vault token to the specified cluster via email.
// @Summary Send Vault token to a specific cluster
// @Description This endpoint mails the cluster's Vault token to its mail-to addresses (the cluster's external users left out), each as a one-time link (api-secret-reveal), never in the mail.
// @Tags ClusterVault
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Vault token sent successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/send-vault-token [post]
func (repman *ReplicationManager) handlerMuxClusterSendVaultToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		go repman.mailVaultTokenReveal(mycluster)
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxClusterMonitorSchemas triggers the monitoring of schemas for a given cluster.
// @Summary Monitor schemas for a specific cluster
// @Description This endpoint triggers the monitoring of schemas for the specified cluster.
// @Tags ClusterMonitor
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Successfully triggered schema monitoring"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/monitor-schemas [post]
func (repman *ReplicationManager) handlerMuxClusterMonitorSchemas(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		go mycluster.SetWaitMonitorSchema()
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
	}
}

// handlerMuxClusterSchemaChecksumAllTable handles the checksum calculation for all tables in a given cluster.
// @Summary Calculate checksum for all tables in a specific cluster
// @Description This endpoint triggers the checksum calculation for all tables in the specified cluster.
// @Tags ClusterSchema
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Successfully triggered checksum calculation for all tables"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/checksum-all-tables [post]
func (repman *ReplicationManager) handlerMuxClusterSchemaChecksumAllTable(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		master := mycluster.GetMaster()
		if master == nil || len(master.Tables) == 0 {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
				"Checksum all tables requested; schema cache empty. Triggered schema monitoring; re-run checksum after cache is ready.")
			mycluster.SetWaitMonitorSchema()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			json.NewEncoder(w).Encode(map[string]string{
				"message": "schema cache empty; schema monitoring triggered; retry checksum after cache is populated",
			})
			return
		}
		go mycluster.CheckAllTableChecksum()
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
	}
}

// handlerMuxClusterChecksumSchema handles the checksum calculation for a specific table in a given cluster.
// @Summary Calculate checksum for a specific schema in a specific cluster
// @Description This endpoint triggers the checksum calculation for all tables in a schema in the specified cluster.
// @Tags ClusterSchema
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param schemaName path string true "Schema Name"
// @Success 200 {string} string "Successfully triggered checksum calculation for the schema"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/schema/{schemaName}/all/actions/checksum-schema [post]
func (repman *ReplicationManager) handlerMuxClusterChecksumSchema(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		go mycluster.CheckAllTableChecksumSchema(vars["schemaName"])
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
	}
}

// writeChecksumTableUnavailable answers the request and returns true when a
// checksum or a repair of schema.table cannot start: 503 when the cluster has
// no known master, 404 when the table is missing from the master's table
// dictionary (a schema refresh is then requested, so a retry can succeed).
// It returns false, writing nothing, when the checksum can start (#2465).
func writeChecksumTableUnavailable(w http.ResponseWriter, mycluster *cluster.Cluster, schema string, table string) bool {
	_, _, err := mycluster.ChecksumTableEntry(schema, table)
	if err == nil {
		return false
	}
	code := http.StatusServiceUnavailable
	if errors.Is(err, cluster.ErrChecksumTableUnknown) {
		code = http.StatusNotFound
		mycluster.SetWaitMonitorSchema()
	}
	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Checksum of table %s.%s refused: %s", schema, table, err)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"message": fmt.Sprintf("checksum of %s.%s not started: %s", schema, table, err)})
	return true
}

// handlerMuxClusterSchemaChecksumTable handles the checksum calculation for a specific table in a given cluster.
// @Summary Calculate checksum for a specific table in a specific cluster
// @Description This endpoint triggers the checksum calculation for a specific table in the specified cluster.
// @Tags ClusterSchema
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param schemaName path string true "Schema Name"
// @Param tableName path string true "Table Name"
// @Success 200 {string} string "Successfully triggered checksum calculation for the table"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {object} map[string]string "Table not in the master's table dictionary; schema monitoring triggered; retry after the next schema refresh"
// @Failure 500 {string} string "No cluster"
// @Failure 503 {object} map[string]string "Master not discovered"
// @Router /api/clusters/{clusterName}/schema/{schemaName}/{tableName}/actions/checksum-table [post]
func (repman *ReplicationManager) handlerMuxClusterSchemaChecksumTable(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		if !writeChecksumTableUnavailable(w, mycluster, vars["schemaName"], vars["tableName"]) {
			go mycluster.CheckTableChecksum(vars["schemaName"], vars["tableName"])
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
	}
}

// handlerMuxClusterSchemaChecksumCancel cancels the table checksums running in a given cluster.
// @Summary Cancel the running table checksums of a specific cluster
// @Description Each running table checksum ends NA before its next chunk or at its next wait turn for a replica (30 s at most); a checksum of all tables or of a schema stops its loop. A checksum started after the cancel runs.
// @Tags ClusterSchema
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Cancel sent to the running table checksums"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/checksum-cancel [post]
func (repman *ReplicationManager) handlerMuxClusterSchemaChecksumCancel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		mycluster.CancelTableChecksum()
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
	}
}

// handlerMuxClusterSchemaChecksumRepairAllTable handles the repair checksum  for all tables in a given cluster.
// @Summary Compute Repair for all tables in a specific cluster
// @Description This endpoint triggers the checksum calculation for all tables in the specified cluster.
// @Tags ClusterSchema
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Successfully triggered checksum calculation for all tables"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/checksum-repair-all-tables [post]
func (repman *ReplicationManager) handlerMuxClusterSchemaChecksumRepairAllTable(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		master := mycluster.GetMaster()
		if master == nil || len(master.Tables) == 0 {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
				"Repair Checksum all tables requested; schema cache empty. Triggered schema monitoring; re-run checksum after cache is ready.")
			mycluster.SetWaitMonitorSchema()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			json.NewEncoder(w).Encode(map[string]string{
				"message": "schema cache empty; schema monitoring triggered; retry checksum after cache is populated",
			})
			return
		}
		go mycluster.RepairAllTableChecksum()
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
	}
}

// handlerMuxClusterSchemaChecksumRepairTable handles repair after checksum calculation for a specific table in a given cluster.
// @Summary Repair checksum error for a specific table in a specific cluster
// @Description This endpoint triggers the checksum calculation for a specific table in the specified cluster.
// @Tags ClusterSchema
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param schemaName path string true "Schema Name"
// @Param tableName path string true "Table Name"
// @Success 200 {string} string "Successfully triggered checksum calculation for the table"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {object} map[string]string "Table not in the master's table dictionary; schema monitoring triggered; retry after the next schema refresh"
// @Failure 500 {string} string "No cluster"
// @Failure 503 {object} map[string]string "Master not discovered"
// @Router /api/clusters/{clusterName}/schema/{schemaName}/{tableName}/actions/checksum-repair-table [post]
func (repman *ReplicationManager) handlerMuxClusterSchemaChecksumRepairTable(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		if !writeChecksumTableUnavailable(w, mycluster, vars["schemaName"], vars["tableName"]) {
			go mycluster.RepairOneTableChecksum(vars["schemaName"], vars["tableName"])
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
	}
}

// handlerMuxClusterSchemaAnalyzeAllTables handles the analyze calculation for all tables in a given cluster.
// @Summary Calculate analyze for all tables in a specific cluster
// @Description This endpoint triggers the analyze calculation for all tables in the specified cluster.
// @Tags ClusterSchema
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Successfully triggered analyze calculation for all tables"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/analyze-all-tables/{persistent} [post]
func (repman *ReplicationManager) handlerMuxClusterSchemaAnalyzeAllTables(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		persistent := mycluster.Conf.AnalyzeUsePersistent
		if strings.ToUpper(vars["persistent"]) == "TRUE" {
			persistent = true
		} else if strings.ToUpper(vars["persistent"]) == "FALSE" {
			persistent = false
		}

		go mycluster.JobAnalyzeSQL(persistent)
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
	}
}

// handlerMuxClusterAnalyzeSchema handles the analyze calculation for a specific table in a given cluster.
// @Summary Calculate analyze for a specific schema in a specific cluster
// @Description This endpoint triggers the analyze calculation for all tables in a schema in the specified cluster.
// @Tags ClusterSchema
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param schemaName path string true "Schema Name"
// @Success 200 {string} string "Successfully triggered analyze calculation for the schema"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/schema/{schemaName}/all/actions/analyze-schema/{persistent} [post]
func (repman *ReplicationManager) handlerMuxClusterAnalyzeSchema(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		persistent := mycluster.Conf.AnalyzeUsePersistent
		if strings.ToUpper(vars["persistent"]) == "TRUE" {
			persistent = true
		} else if strings.ToUpper(vars["persistent"]) == "FALSE" {
			persistent = false
		}
		if vars["schemaName"] == "" {
			http.Error(w, "No schema name provided", http.StatusBadRequest)
			return
		}
		go mycluster.JobAnalyzeSchema(vars["schemaName"], "", persistent)
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
	}
}

// handlerMuxClusterSchemaAnalyzeTable handles the analyze calculation for a specific table in a given cluster.
// @Summary Calculate analyze for a specific table in a specific cluster
// @Description This endpoint triggers the analyze calculation for a specific table in the specified cluster.
// @Tags ClusterSchema
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param schemaName path string true "Schema Name"
// @Param tableName path string true "Table Name"
// @Success 200 {string} string "Successfully triggered analyze calculation for the table"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/schema/{schemaName}/{tableName}/actions/analyze-table/{persistent} [post]
func (repman *ReplicationManager) handlerMuxClusterSchemaAnalyzeTable(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		if vars["schemaName"] == "" {
			http.Error(w, "No schema name provided", http.StatusBadRequest)
			return
		}

		if vars["tableName"] == "" {
			http.Error(w, "No table name provided", http.StatusBadRequest)
			return
		}

		persistent := mycluster.Conf.AnalyzeUsePersistent
		if strings.ToUpper(vars["persistent"]) == "TRUE" {
			persistent = true
		} else if strings.ToUpper(vars["persistent"]) == "FALSE" {
			persistent = false
		}
		go mycluster.JobAnalyzeSchema(vars["schemaName"], vars["tableName"], persistent)
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
	}
}

// handlerMuxClusterSchemaUniversalTable handles the setting of a universal table for a given cluster.
// @Summary Set a universal table for a specific cluster
// @Description This endpoint sets a universal table for the specified cluster.
// @Tags ClusterSchema
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param schemaName path string true "Schema Name"
// @Param tableName path string true "Table Name"
// @Success 200 {string} string "Successfully set universal table"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/schema/{schemaName}/{tableName}/actions/universal-table [post]
func (repman *ReplicationManager) handlerMuxClusterSchemaUniversalTable(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		for _, pri := range mycluster.Proxies {
			if pr, ok := pri.(cluster.TableSharder); ok {
				go pr.SetUniversalTable(vars["schemaName"], vars["tableName"])
			}
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
	}
}

// handlerMuxClusterSchemaReshardTable handles the resharding of a table for a given cluster.
// @Summary Reshard a table for a specific cluster
// @Description This endpoint triggers the resharding of a table for the specified cluster.
// @Tags ClusterSchema
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param schemaName path string true "Schema Name"
// @Param tableName path string true "Table Name"
// @Param clusterList path string false "Cluster List"
// @Success 200 {string} string "Successfully triggered resharding of the table"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/schema/{schemaName}/{tableName}/actions/reshard-table/{clusterList} [post]
// @Router /api/clusters/{clusterName}/schema/{schemaName}/{tableName}/actions/reshard-table [post]
func (repman *ReplicationManager) handlerMuxClusterSchemaReshardTable(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		for _, pri := range mycluster.Proxies {
			if pr, ok := pri.(cluster.TableSharder); ok {
				clusters := mycluster.GetClusterListFromShardProxy(mycluster.Conf.MdbsProxyHosts)
				if vars["clusterList"] == "" {
					pr.ReshardTable(vars["schemaName"], vars["tableName"], cluster.ShardingClusters(clusters))
				} else {
					var clustersFilter map[string]*cluster.Cluster
					for _, c := range clusters {
						if strings.Contains(vars["clusterList"], c.GetName()) {
							clustersFilter[c.GetName()] = c
						}
					}
					pr.ReshardTable(vars["schemaName"], vars["tableName"], cluster.ShardingClusters(clustersFilter))
				}
			}
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
	}
}

// handlerMuxClusterSchemaMoveTable handles the movement of a table to a different shard cluster.
// @Summary Move a table to a different shard cluster
// @Description This endpoint moves a table to a different shard cluster for the specified cluster.
// @Tags ClusterSchema
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param schemaName path string true "Schema Name"
// @Param tableName path string true "Table Name"
// @Param clusterShard path string true "Cluster Shard"
// @Success 200 {string} string "Successfully moved table"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/schema/{schemaName}/{tableName}/actions/move-table/{clusterShard} [post]
func (repman *ReplicationManager) handlerMuxClusterSchemaMoveTable(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "Source cluster not found", http.StatusNotFound)
		return
	}

	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}

	// Validate required parameters
	if vars["clusterShard"] == "" {
		http.Error(w, "Destination cluster name is required", http.StatusBadRequest)
		return
	}
	if vars["schemaName"] == "" || vars["tableName"] == "" {
		http.Error(w, "Schema name and table name are required", http.StatusBadRequest)
		return
	}

	// Get destination cluster
	destcluster := repman.getClusterByName(vars["clusterShard"])
	if destcluster == nil {
		http.Error(w, "Destination cluster not found", http.StatusNotFound)
		return
	}

	// Find shard proxy and move table
	for _, pri := range mycluster.Proxies {
		if pr, ok := pri.(cluster.TableSharder); ok {
			pr.MoveTable(vars["schemaName"], vars["tableName"], destcluster)
			return
		}
	}

	// No shard proxy found
	http.Error(w, "No MariaDB shard proxy found in cluster", http.StatusBadRequest)
}

// handlerMuxClusterSchema handles the retrieval of schema information for a given cluster.
// @Summary Retrieve schema information for a specific cluster
// @Description This endpoint retrieves the schema information for the specified cluster.
// @Tags ClusterSchema
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {object} map[string]interface{} "Schema information"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/schema [get]
func (repman *ReplicationManager) handlerMuxClusterSchema(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		e := json.NewEncoder(w)
		e.SetIndent("", "\t")
		if mycluster.GetMaster() != nil {
			err := e.Encode(mycluster.GetMaster().GetDictTables())
			if err != nil {
				http.Error(w, "Encoding error in settings", http.StatusInternalServerError)
				return
			}
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
	}
}

// handlerMuxClusterSchemaEvents handles the retrieval of the scheduled database event consistency of a cluster.
// @Summary Retrieve the scheduled database event consistency of a specific cluster
// @Description Scheduled database events (MySQL/MariaDB EVENT objects) as the last schema scan collected them on the master and the replicas (monitoring-schema-events), compared with the master: per server the collection state (checked, unavailable, unsupported, not-checked) and, for a replica, the comparison (consistent, different, not-checked); per event its presence, status class (active, disabled, unknown) and definition CRC64 on each checked server, and its drifts (missing, extra, definition, definer, status). A server absent from an event's nodes was not checked: it is never reported missing. It never carries an event definition, schedule, comment or definer. Observational only: the schema drift signal is WARN0164. enabled is false, with no server and no event, when monitoring-schema-events is off. Requires db-show-schema (or cluster-sharding, through /schema).
// @Tags ClusterSchema
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {object} cluster.EventSchemaView "Scheduled database event consistency"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/schema/events [get]
func (repman *ReplicationManager) handlerMuxClusterSchemaEvents(w http.ResponseWriter, r *http.Request) {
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
	e := json.NewEncoder(w)
	e.SetIndent("", "\t")
	if err := e.Encode(mycluster.GetEventSchemaView()); err != nil {
		http.Error(w, "Encoding error in schema events", http.StatusInternalServerError)
	}
}

// handlerDiffVariables handles the retrieval of variable differences for a given cluster.
// @Summary Retrieve variable differences for a specific cluster
// @Description This endpoint retrieves the variable differences for the specified cluster.
// @Tags Cluster
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {array} cluster.VariableDiff "List of variable differences"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/diffvariables [get]
func (repman *ReplicationManager) handlerDiffVariables(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		vars := mycluster.DiffVariables
		if vars == nil {
			vars = []cluster.VariableDiff{}
		}
		e := json.NewEncoder(w)
		e.SetIndent("", "\t")
		err := e.Encode(vars)
		if err != nil {
			http.Error(w, "Encoding error for DiffVariables", http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerRotatePasswords rotates the passwords for a given cluster.
// @Summary Rotate passwords for a specific cluster
// @Description This endpoint rotates the passwords for the specified cluster. Outside Vault it is refused (409) while monitoring-secret-versioning is off: the new passwords would live only in memory (#2042). Other refusals: a database down, replication stopped on a replica, a credential set in a config file, no encryption key, monitoring-save-config off.
// @Tags ClusterActions
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Successfully rotated passwords"
// @Failure 403 {string} string "No valid ACL"
// @Failure 409 {string} string "Password rotation refused: <reason>"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/rotate-passwords [post]
func (repman *ReplicationManager) handlerRotatePasswords(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		respondPasswordRotation(w, mycluster)
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// respondPasswordRotation starts the rotation, or answers 409 with the reason (#2042)
func respondPasswordRotation(w http.ResponseWriter, cl *cluster.Cluster) {
	if err := cl.StartPasswordRotation(); err != nil {
		http.Error(w, "Password rotation refused: "+err.Error(), http.StatusConflict)
	}
}

// handlerMuxClusterGraphiteFilterList handles the retrieval of Graphite filter list for a given cluster.
// @Summary Retrieve Graphite filter list for a specific cluster
// @Description This endpoint retrieves the Graphite filter list for the specified cluster.
// @Tags ClusterGraphite
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {array} string "List of Graphite filters"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Internal Server Error"
// @Router /api/clusters/{clusterName}/graphite-filterlist [get]
func (repman *ReplicationManager) handlerMuxClusterGraphiteFilterList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		e := json.NewEncoder(w)
		e.SetIndent("", "\t")
		list := mycluster.GetGraphiteFilterList()
		err := e.Encode(list)
		if err != nil {
			http.Error(w, "Encoding error", http.StatusInternalServerError)
			return
		}

	} else {

		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxClusterSetGraphiteFilterList sets the Graphite filter list for a given cluster.
// @Summary Set Graphite filter list for a specific cluster
// @Description This endpoint sets the Graphite filter list for the specified cluster.
// @Tags ClusterGraphite
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param filterType path string true "Filter Type"
// @Param body body cluster.GraphiteFilterList true "Graphite Filter List"
// @Success 200 {string} string "Filterlist updated"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/settings/actions/set-graphite-filterlist/{filterType} [post]
func (repman *ReplicationManager) handlerMuxClusterSetGraphiteFilterList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	var gfilter cluster.GraphiteFilterList
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		err := json.NewDecoder(r.Body).Decode(&gfilter)
		if err != nil {
			http.Error(w, fmt.Sprintf("Decode error :%s", err.Error()), http.StatusInternalServerError)
			return
		}

		err = mycluster.SetGraphiteFilterList(vars["filterType"], gfilter)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		w.Write([]byte("Filterlist updated"))
		return
	} else {

		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxClusterReloadGraphiteFilterList handles the reloading of Graphite filter list for a given cluster.
// @Summary Reload Graphite filter list for a specific cluster
// @Description This endpoint reloads the Graphite filter list for the specified cluster.
// @Tags ClusterGraphite
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Successfully reloaded Graphite filter list"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/settings/actions/reload-graphite-filterlist [post]
func (repman *ReplicationManager) handlerMuxClusterReloadGraphiteFilterList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		go mycluster.ReloadGraphiteFilterList()
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxClusterResetGraphiteFilterList handles the reset of Graphite filter list for a given cluster.
// @Summary Reset Graphite filter list for a specific cluster
// @Description This endpoint resets the Graphite filter list for the specified cluster.
// @Tags ClusterGraphite
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param template path string true "Template"
// @Success 200 {string} string "Successfully reset Graphite filter list"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/settings/actions/reset-graphite-filterlist/{template} [post]
func (repman *ReplicationManager) handlerMuxClusterResetGraphiteFilterList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		mycluster.SetGraphiteWhitelistTemplate(vars["template"])
		if err := mycluster.ResetFilterListRegexp(); err != nil {
			http.Error(w, fmt.Sprintf("Error while reset filterlist: %s", err.Error()), http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxClusterGetJobEntries retrieves job entries for a specific cluster.
// @Summary Retrieve job entries for a specific cluster
// @Description This endpoint retrieves the job entries for the specified cluster.
// @Tags Cluster
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {array} map[string]interface{} "List of job entries"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found"
// @Router /api/clusters/{clusterName}/jobs [get]
func (repman *ReplicationManager) handlerMuxClusterGetJobEntries(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		entries, _ := mycluster.JobsGetEntries()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(entries)
	} else {
		http.Error(w, "Cluster Not Found", http.StatusInternalServerError)
		return
	}
}

// handlerMuxAcceptSubscription handles the acceptance of a subscription for a given cluster.
// @Summary Accept a subscription for a specific cluster
// @Description This endpoint accepts a subscription for the specified cluster.
// @Tags Cloud18
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param body body cluster.UserForm true "User Form"
// @Success 200 {string} string "Email sent to sponsor!"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Error accepting subscription"
// @Router /api/clusters/{clusterName}/sales/accept-subscription [post]
func (repman *ReplicationManager) handlerMuxAcceptSubscription(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)

	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "No valid cluster", http.StatusInternalServerError)
		return
	}

	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}

	// if mycluster.Conf.Cloud18DatabaseReadSrvRecord == "" {
	// 	http.Error(w, "Empty Read Srv Record", http.StatusForbidden)
	// 	return
	// }

	// if mycluster.Conf.Cloud18DatabaseReadWriteSrvRecord == "" {
	// 	http.Error(w, "Empty Read-Write Srv Record", http.StatusForbidden)
	// 	return
	// }

	// if mycluster.Conf.Cloud18DatabaseReadWriteSplitSrvRecord == "" {
	// 	http.Error(w, "Empty Read-Write Split Srv Record", http.StatusForbidden)
	// 	return
	// }

	var userform cluster.UserForm
	//decode request into UserCredentials struct
	err := json.NewDecoder(r.Body).Decode(&userform)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, "Error in request")
		return
	}

	uinfomap, err := repman.GetJWTClaims(r)
	if err != nil {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, "Error parsing JWT: %s", err.Error())
		return
	}

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Processing sponsorship for %s with %s as sponsor", mycluster.Name, userform.Username)

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Setting up db credentials for sponsor of cluster %s", mycluster.Name)

	suser, spass := misc.SplitPair(mycluster.Conf.GetDecryptedValue("cloud18-sponsor-user-credentials"))
	if suser == "" {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "No sponsor db credentials found. Generating sponsor db credentials")
		suser = "sponsor"
	}
	if spass == "" {
		spass, _ = mycluster.GeneratePassword()
	}

	err = repman.setClusterSetting(mycluster, "cloud18-sponsor-user-credentials", base64.StdEncoding.EncodeToString([]byte(suser+":"+spass)))
	// if err != nil {
	// 	http.Error(w, "Error setting sponsor db credentials :"+err.Error(), http.StatusInternalServerError)
	// 	return
	// }

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Setting up db credentials for dba of cluster %s", mycluster.Name)

	duser, dpass := misc.SplitPair(mycluster.Conf.GetDecryptedValue("cloud18-dba-user-credentials"))
	if duser == "" {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "No dba database credentials found. Generating dba credentials")
		duser = "dba"
	}
	if dpass == "" {
		dpass, _ = mycluster.GeneratePassword()
	}

	err = repman.setClusterSetting(mycluster, "cloud18-dba-user-credentials", base64.StdEncoding.EncodeToString([]byte(duser+":"+dpass)))
	// if err != nil {
	// 	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "The sponsorship process for %s is proceeding without creating a DBA user, as it does not impact the sponsor's operations", mycluster.Name)
	// }

	err = repman.AcceptSubscription(userform, mycluster)
	if err != nil {
		// Reset sponsor credentials if failed
		repman.setClusterSetting(mycluster, "cloud18-sponsor-user-credentials", base64.StdEncoding.EncodeToString([]byte("")))
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error accepting subscription : %v", err)
		http.Error(w, "Error accepting subscription :"+err.Error(), http.StatusInternalServerError)
		return
	}

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, "ALERTOK", "User %s registered as sponsor successfully", userform.Username)

	if repman.Conf.Cloud18SalesSubscriptionValidateScript != "" {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Executing script after sponsor validated")
		repman.BashScriptSalesSubscriptionValidate(mycluster, userform.Username, uinfomap["User"])
	} else {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "No script to execute after sponsor validated")
	}

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Sending sponsor activation email to user %s", userform.Username)

	err = repman.SendSponsorActivationMail(mycluster, userform)
	if err != nil {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, "ALERT", "Failed to send sponsor activation email to %s: %v", userform.Username, err)
		http.Error(w, "Error sending email :"+err.Error(), http.StatusInternalServerError)
		return
	}

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Sponsor activation email sent to %s", userform.Username)

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Sending sponsor db credentials to user %s", userform.Username)

	err = repman.SendSponsorCredentialsMail(mycluster)
	if err != nil {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, "ALERT", "Failed to send sponsor db credentials to %s: %v", userform.Username, err)
		http.Error(w, "Error sending email :"+err.Error(), http.StatusInternalServerError)
		return
	}

	err = repman.SendDBACredentialsMail(mycluster, "dbops", "admin")
	if err != nil {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Failed to send dba db credentials to dbops: %v", err)
	}

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Sponsor DB credentials sent!")

	w.WriteHeader(http.StatusOK)
	w.Write([]byte("Email sent to sponsor!"))
}

// handlerMuxRejectSubscription handles the rejection of a subscription for a given cluster.
// @Summary Reject a subscription for a specific cluster
// @Description This endpoint rejects a subscription for the specified cluster.
// @Tags Cloud18
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param body body cluster.UserForm true "User Form"
// @Success 200 {string} string "Subscription removed!"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Error removing subscription"
// @Router /api/clusters/{clusterName}/sales/refuse-subscription [post]
func (repman *ReplicationManager) handlerMuxRejectSubscription(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)

	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "No valid cluster", http.StatusInternalServerError)
		return
	}

	var userform cluster.UserForm
	//decode request into UserCredentials struct
	err := json.NewDecoder(r.Body).Decode(&userform)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, "Error in request")
		return
	}

	uinfomap, err := repman.GetJWTClaims(r)
	if err != nil {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, "Error parsing JWT: %s", err.Error())
		return
	}

	// If user is not the submitter, check if he has the right to reject
	if uinfomap["User"] != userform.Username {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
	}

	err = repman.CancelSubscription(userform, mycluster)
	if err != nil {
		http.Error(w, "Error removing subscription :"+err.Error(), http.StatusInternalServerError)
		return
	}

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, "ALERT", "Pending subscription for %s is rejected!", userform.Username)

	err = repman.SendPendingRejectionMail(mycluster, userform)
	if err != nil {
		http.Error(w, "Error sending rejection mail :"+err.Error(), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write([]byte("Subscription removed!"))
}

// handlerMuxRemoveSponsor handles the removal of a sponsor from a given cluster.
// @Summary Remove a sponsor from a specific cluster
// @Description This endpoint removes a sponsor from the specified cluster.
// @Tags Cloud18
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param body body cluster.UserForm true "User Form"
// @Success 200 {string} string "Sponsor subscription removed!"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Error removing sponsor subscription"
// @Router /api/clusters/{clusterName}/sales/end-subscription [post]
func (repman *ReplicationManager) handlerMuxRemoveSponsor(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)

	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "No valid cluster", http.StatusInternalServerError)
		return
	}

	var userform cluster.UserForm
	//decode request into UserCredentials struct
	err := json.NewDecoder(r.Body).Decode(&userform)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, "Error in request")
		return
	}

	uinfomap, err := repman.GetJWTClaims(r)
	if err != nil {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, "Error parsing JWT: %s", err.Error())
		return
	}

	// If user is not the submitter, check if he has the right to remove sponsor
	if uinfomap["User"] != userform.Username {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, "ALERT", "Ending subscription from sponsor %s for cluster %s by %s", userform.Username, mycluster.Name, uinfomap["User"])
	} else {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, "ALERT", "Ending subscription for cluster %s by %s", mycluster.Name, uinfomap["User"])
	}

	err = repman.EndSubscription(userform, mycluster)
	if err != nil {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error removing sponsor subscription: %s", err)
		http.Error(w, "Error removing sponsor subscription :"+err.Error(), http.StatusInternalServerError)
		return
	}

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Revoking db privileges from sponsor %s for cluster %s", userform.Username, mycluster.Name)
	mycluster.RevokeDBUserGrants(mycluster.GetSponsorUser())

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Removing sponsor db credentials for cluster %s", mycluster.Name)
	repman.setClusterSetting(mycluster, "cloud18-sponsor-user-credentials", base64.StdEncoding.EncodeToString([]byte("")))

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Changing dba credentials for cluster %s", mycluster.Name)
	dpass, _ := mycluster.GeneratePassword()
	repman.setClusterSetting(mycluster, "cloud18-dba-user-credentials", base64.StdEncoding.EncodeToString([]byte("dba:"+dpass)))

	if repman.Conf.Cloud18SalesUnsubscribeScript != "" {
		repman.BashScriptSalesUnsubscribe(mycluster, userform.Username, uinfomap["User"])
	}

	err = repman.SendSponsorUnsubscribeMail(mycluster, userform)
	if err != nil {
		http.Error(w, "Error sending rejection mail :"+err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("Sponsor subscription removed!"))
}

type CredentialMailForm struct {
	Username       string `json:"username"`
	CredentialType string `json:"type"`
}

// handlerMuxSendCredentials sends the credentials to the specified user via email.
// @Summary Send credentials to a specific user
// @Description This endpoint sends the credentials to the specified user via email.
// @Tags User
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param body body CredentialMailForm true "Credential Mail Form"
// @Success 200 {string} string "Credentials sent to user!"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Error sending email"
// @Router /api/clusters/{clusterName}/users/send-credentials [post]
func (repman *ReplicationManager) handlerMuxSendCredentials(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)

	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "No valid cluster", http.StatusInternalServerError)
		return
	}

	valid, delegator := repman.IsValidClusterACL(r, mycluster)
	if !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}

	duser, ok := mycluster.GetAPIUsers()[delegator]
	if !ok {
		http.Error(w, "User does not exists", http.StatusBadRequest)
		return
	}

	var credForm CredentialMailForm
	//decode request into UserCredentials struct
	err := json.NewDecoder(r.Body).Decode(&credForm)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, "Error in request")
		return
	}

	u, ok := mycluster.GetAPIUsers()[credForm.Username]
	if !ok {
		http.Error(w, "User does not exists", http.StatusBadRequest)
		return
	}

	to := repman.userEmail(u.User)

	switch credForm.CredentialType {
	case "db":
		if !duser.Roles[config.RoleDBOps] && !(duser.Roles[config.RoleExtDBOps] && duser.User == u.User) {
			http.Error(w, "Delegator has no ACL to send DBA Credentials", http.StatusForbidden)
			return
		}

		err = repman.SendDBACredentialsMail(mycluster, to, delegator)
		if err != nil {
			http.Error(w, "Error sending email :"+err.Error(), http.StatusInternalServerError)
			return
		}

		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "DBA Credentials sent to %s. Delegator: %s", to, delegator)
	case "sys":
		if !duser.Roles[config.RoleSysOps] && !(duser.Roles[config.RoleExtSysOps] && duser.User == u.User) {
			http.Error(w, "Delegator has no ACL to send DBA Credentials", http.StatusForbidden)
			return
		}
		err = repman.SendSysAdmCredentialsMail(mycluster, to, delegator)
		if err != nil {
			http.Error(w, "Error sending email :"+err.Error(), http.StatusInternalServerError)
			return
		}

		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "SysAdm Credentials sent to %s. Delegator: %s", to, delegator)
	case "sponsor":
		if !duser.Roles[config.RoleSysOps] && !(duser.Roles[config.RoleSponsor] && duser.User == u.User) {
			http.Error(w, "Delegator has no ACL to send DBA Credentials", http.StatusForbidden)
			return
		}

		err = repman.SendSponsorCredentialsMail(mycluster)
		if err != nil {
			http.Error(w, "Error sending email :"+err.Error(), http.StatusInternalServerError)
			return
		}

		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Sponsor Credentials sent to %s. Delegator: %s", to, delegator)
	default:
		http.Error(w, "Invalid credential type :"+credForm.CredentialType, http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write([]byte("Credentials sent to user!"))
}

// handlerMuxRefreshStagingCluster handles the HTTP request to refresh the staging cluster.
// @Summary Refresh Staging Cluster
// @Description Refreshes the staging cluster specified by the cluster name in the URL.
// @Tags ClusterActions
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Staging cluster refresh initiated"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/staging-refresh [post]
func (repman *ReplicationManager) handlerMuxRefreshStagingCluster(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		go mycluster.RefreshStaging(mycluster, "") // "" means no GTID sync needed since restore from same cluster
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxReloadStagingScript handles the HTTP request to reload the staging script.
// @Summary Reload Staging Script
// @Description Reloads the staging script specified by the cluster name in the URL.
// @Tags ClusterActions
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Staging script reloaded"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/staging-reload-script [post]
func (repman *ReplicationManager) handlerMuxReloadStagingScript(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		err := mycluster.ReloadStagingScript()
		if err != nil {
			http.Error(w, "Error reloading staging script :"+err.Error(), http.StatusInternalServerError)
			return
		}

		w.WriteHeader(http.StatusOK)
		w.Write([]byte("Staging script reloaded"))
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxSubscribeExternalOps handles the registration of external operations for a given cluster.
// @Summary subscribe external operations for a specific cluster
// @Description This endpoint subscribes external operations for the specified cluster.
// @Tags Cloud18
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param body body CloudUserForm true "User Form"
// @Success 200 {string} string "Email sent to sponsor!"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Error subscribing external operations"
// @Router /api/clusters/{clusterName}/ext-role/subscribe [post]
func (repman *ReplicationManager) handlerMuxSubscribeExternalOps(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)

	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "No valid cluster", http.StatusInternalServerError)
		return
	}

	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}

	var userform CloudUserForm
	//decode request into UserCredentials struct
	err := json.NewDecoder(r.Body).Decode(&userform)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, "Error in request")
		return
	}

	partner, ok := repman.GetPartnerByMail(userform.Username)
	if !ok {
		http.Error(w, "Invalid partner", http.StatusInternalServerError)
		return
	}

	uinfomap, err := repman.GetJWTClaims(r)
	if err != nil {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, "Error parsing JWT: %s", err.Error())
		return
	}

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Registering external operations for %s with %s as %s", mycluster.Name, userform.Username, userform.Roles)

	err = repman.RegisterExternalOps(userform, mycluster, uinfomap["User"])
	if err != nil {
		http.Error(w, "Error subscribing external operations :"+err.Error(), http.StatusInternalServerError)
		return
	}

	err = repman.SendSponsorExternalOpsSubscriptionMail(mycluster, userform, partner)
	if err != nil {
		http.Error(w, "Error sending email to sponsor :"+err.Error(), http.StatusInternalServerError)
		return
	}

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Partner %s requested as %s successfully", userform.Username, userform.Roles)

	w.WriteHeader(http.StatusOK)
	w.Write([]byte("Email sent to sponsor!"))
}

// handlerMuxQuoteExternalOps handles the quoting of external operations for a given cluster.
// @Summary Quote external operations for a specific cluster
// @Description This endpoint quotes external operations for the specified cluster.
// @Tags Cloud18
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param body body CloudUserForm true "User Form"
// @Success 200 {string} string "Email sent to sponsor!"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Error accepting external operations"
// @Router /api/clusters/{clusterName}/ext-role/quote [post]
func (repman *ReplicationManager) handlerMuxQuoteExternalOps(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)

	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "No valid cluster", http.StatusInternalServerError)
		return
	}

	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}

	var userform CloudUserForm
	//decode request into UserCredentials struct
	err := json.NewDecoder(r.Body).Decode(&userform)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, "Error in request")
		return
	}

	uinfomap, err := repman.GetJWTClaims(r)
	if err != nil {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, "Error parsing JWT: %s", err.Error())
		return
	}

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Update external operations for %s with %s as %s", mycluster.Name, userform.Username, userform.Roles)

	err = repman.QuoteExternalOps(userform, mycluster, uinfomap["User"])
	if err != nil {
		http.Error(w, "Error accepting external operations :"+err.Error(), http.StatusInternalServerError)
		return
	}

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Sending external ops quotation email to user %s", userform.Username)

	err = repman.SendExternalOpsSubscriptionMail(mycluster, userform)
	if err != nil {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Failed to send external ops quotation email to %s: %v", userform.Username, err)
		http.Error(w, "Error sending email :"+err.Error(), http.StatusInternalServerError)
		return
	}

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "External quotation email sent to %s", userform.Username)

	w.WriteHeader(http.StatusOK)
	w.Write([]byte("Email sent to partner!"))
}

// handlerMuxAcceptExternalOps handles the acceptance of external operations for a given cluster.
// @Summary Accept external operations for a specific cluster
// @Description This endpoint accepts external operations for the specified cluster.
// @Tags Cloud18
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param body body CloudUserForm true "User Form"
// @Success 200 {string} string "Email sent to sponsor!"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Error accepting subscription"
// @Router /api/clusters/{clusterName}/ext-role/accept [post]
func (repman *ReplicationManager) handlerMuxAcceptExternalOps(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)

	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "No valid cluster", http.StatusInternalServerError)
		return
	}

	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}

	var userform CloudUserForm
	//decode request into UserCredentials struct
	err := json.NewDecoder(r.Body).Decode(&userform)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, "Error in request")
		return
	}

	partner, ok := repman.GetPartnerByMail(userform.Username)
	if !ok {
		http.Error(w, "Invalid partner", http.StatusInternalServerError)
		return
	}

	uinfomap, err := repman.GetJWTClaims(r)
	if err != nil {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, "Error parsing JWT: %s", err.Error())
		return
	}

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Processing external operations for %s with %s as %s by user %s", mycluster.Name, userform.Username, userform.Roles, uinfomap["User"])

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Setting up db credentials for sponsor of cluster %s", mycluster.Name)

	if userform.Roles == "extdbops" {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Setting up db credentials for dba of cluster %s", mycluster.Name)
		duser, dpass := misc.SplitPair(mycluster.Conf.GetDecryptedValue("cloud18-dba-user-credentials"))
		if duser == "" {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "No dba database credentials found. Generating dba credentials")
			duser = "dba"
		}
		if dpass == "" {
			dpass, _ = mycluster.GeneratePassword()
		}

		// Set dba credentials, return error if failed
		err = repman.setClusterSetting(mycluster, "cloud18-dba-user-credentials", base64.StdEncoding.EncodeToString([]byte(duser+":"+dpass)))
		if err != nil {
			http.Error(w, "Error setting dba db credentials :"+err.Error(), http.StatusInternalServerError)
			return
		}
	}

	err = repman.AcceptExternalOps(userform, mycluster, uinfomap["User"])
	if err != nil {
		http.Error(w, "Error accepting external operations :"+err.Error(), http.StatusInternalServerError)
		return
	}

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "User %s registered as %s successfully", userform.Username, userform.Roles)

	if repman.Conf.Cloud18SalesExternalOpsValidateScript != "" {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Executing script after external ops validated")
		repman.BashScriptExternalOpsValidate(mycluster, userform.Username, userform.Roles, uinfomap["User"])
	} else {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "No script to execute after external ops validated")
	}

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Sending external ops activation email to user %s", userform.Username)

	err = repman.SendExternalOpsActivationMail(mycluster, userform)
	if err != nil {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Failed to send external ops activation email to %s: %v", userform.Username, err)
		http.Error(w, "Error sending email :"+err.Error(), http.StatusInternalServerError)
		return
	}

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "External activation email sent to %s", userform.Username)

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Sending external ops activation email to sponsor %s", mycluster.GetSponsorEmail())

	err = repman.SendSponsorExternalOpsActivationMail(mycluster, userform.Roles, partner)
	if err != nil {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Failed to send external ops activation email to %s: %v", mycluster.GetSponsorEmail(), err)
		http.Error(w, "Error sending email :"+err.Error(), http.StatusInternalServerError)
		return
	}

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "External activation email sent to %s", mycluster.GetSponsorEmail())

	if userform.Roles == "extdbops" {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Sending dba db credentials to user %s", userform.Username)
		err = repman.SendDBACredentialsMail(mycluster, userform.Username, uinfomap["User"])
		if err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Failed to send dba db credentials to %s: %v", userform.Username, err)
			http.Error(w, "Error sending email :"+err.Error(), http.StatusInternalServerError)
			return
		}
	} else if userform.Roles == "extsysops" {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Sending sysadm db credentials to user %s", userform.Username)
		err = repman.SendSysAdmCredentialsMail(mycluster, userform.Username, uinfomap["User"])
		if err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Failed to send sysadm db credentials to %s: %v", userform.Username, err)
			http.Error(w, "Error sending email :"+err.Error(), http.StatusInternalServerError)
			return
		}
	}

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "External ops credentials sent!")

	w.WriteHeader(http.StatusOK)
	w.Write([]byte("Email sent to sponsor!"))
}

// handlerMuxRefuseExternalOps handles the rejection of external operations for a given cluster.
// @Summary Reject external operations for a specific cluster
// @Description This endpoint rejects external operations for the specified cluster.
// @Tags Cloud18
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param body body CloudUserForm true "User Form"
// @Success 200 {string} string "Subscription removed!"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Error removing subscription"
// @Router /api/clusters/{clusterName}/ext-role/refuse [post]
func (repman *ReplicationManager) handlerMuxRefuseExternalOps(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)

	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "No valid cluster", http.StatusInternalServerError)
		return
	}

	var userform CloudUserForm
	//decode request into UserCredentials struct
	err := json.NewDecoder(r.Body).Decode(&userform)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, "Error in request")
		return
	}

	if userform.Reason == "" {
		http.Error(w, "A reason must be provided e.g. 'Subscription expired'", http.StatusInternalServerError)
		return
	}

	partner, ok := repman.GetPartnerByMail(userform.Username)
	if !ok {
		http.Error(w, "Invalid partner", http.StatusInternalServerError)
		return
	}

	uinfomap, err := repman.GetJWTClaims(r)
	if err != nil {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, "Error parsing JWT: %s", err.Error())
		return
	}

	// If user is not the submitter, check if he has the right to reject
	if uinfomap["User"] != userform.Username {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
	}

	err = repman.CancelExternalOps(userform, mycluster)
	if err != nil {
		http.Error(w, "Error removing partnership :"+err.Error(), http.StatusInternalServerError)
		return
	}

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Pending partnership for %s is rejected!", userform.Username)

	err = repman.SendSponsorPendingRejectionExternalOpsMail(mycluster, userform.Roles, partner)
	if err != nil {
		http.Error(w, "Error sending rejection mail to sponsor:"+err.Error(), http.StatusInternalServerError)
		return
	}

	err = repman.SendPartnerPendingRejectionExternalOpsMail(mycluster, userform)
	if err != nil {
		http.Error(w, "Error sending rejection mail to partner:"+err.Error(), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write([]byte("Subscription removed!"))
}

// handlerMuxRemoveExternalOps handles the removal of external operations for a given cluster.
// @Summary Remove external operations for a specific cluster
// @Description This endpoint removes external operations for the specified cluster.
// @Tags Cloud18
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param body body CloudUserForm true "User Form"
// @Success 200 {string} string "Sponsor partnership removed!"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Error removing sponsor partnership"
// @Router /api/clusters/{clusterName}/ext-role/end [post]
func (repman *ReplicationManager) handlerMuxRemoveExternalOps(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)

	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "No valid cluster", http.StatusInternalServerError)
		return
	}

	var userform CloudUserForm
	//decode request into UserCredentials struct
	err := json.NewDecoder(r.Body).Decode(&userform)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, "Error in request")
		return
	}

	partner, ok := repman.GetPartnerByMail(userform.Username)
	if !ok {
		http.Error(w, "Invalid partner", http.StatusInternalServerError)
		return
	}

	if userform.Reason == "" {
		http.Error(w, "A reason must be provided e.g. 'Subscription expired'", http.StatusInternalServerError)
		return
	}

	uinfomap, err := repman.GetJWTClaims(r)
	if err != nil {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, "Error parsing JWT: %s", err.Error())
		return
	}

	// If user is not the submitter, check if he has the right to remove sponsor
	if uinfomap["User"] != userform.Username {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Ending partnership with partner %s for cluster %s by %s", userform.Username, mycluster.Name, uinfomap["User"])
	} else {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Partner %s ending their partnership for cluster %s", uinfomap["User"], mycluster.Name)
	}

	err = repman.EndExternalOps(userform, mycluster)
	if err != nil {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error removing external partnership: %s", err)
		http.Error(w, "Error removing sponsor partnership :"+err.Error(), http.StatusInternalServerError)
		return
	}

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Changing dba credentials for cluster %s", mycluster.Name)
	dpass, _ := mycluster.GeneratePassword()
	err = repman.setClusterSetting(mycluster, "cloud18-dba-user-credentials", base64.StdEncoding.EncodeToString([]byte("dba:"+dpass)))
	// Not fatal because not affecting removal of external ops
	if err != nil {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error setting dba db credentials : %s", err)
		// Continue with the process
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "DBA credentials was not changed, please reset manually. Continuing with the process of removing external ops")
	}

	if repman.Conf.Cloud18SalesExternalOpsStopScript != "" {
		repman.BashScriptSalesUnsubscribe(mycluster, userform.Username, uinfomap["User"])
	}

	err = repman.SendSponsorExternalOpsEndMail(mycluster, userform.Roles, partner)
	if err != nil {
		http.Error(w, "Error sending partnership end mail for sponsor :"+err.Error(), http.StatusInternalServerError)
		return
	}

	err = repman.SendPartnerExternalOpsEndMail(mycluster, userform)
	if err != nil {
		http.Error(w, "Error sending partnership end mail for partner :"+err.Error(), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write([]byte("Sponsor partnership removed!"))
}

// handlerMuxClusterBackups handles the retrieval of backups for a given cluster.
// @Summary Retrieve backups for a specific cluster
// @Description This endpoint retrieves the backups for the specified cluster.
// @Tags ClusterRestic
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param format query string false "Response format" Enums(default,legacy)
// @Success 200 {object} resticSnapshotsResponse "Snapshots with repository context"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/restic/snapshots [get]
func (repman *ReplicationManager) handlerMuxClusterSnapshots(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		// Get all snapshots
		snapshots := mycluster.GetSnapshots()
		metadataIndex := mycluster.BuildSnapshotMetadataIndex(snapshots)

		// Check for filter query parameter
		filterParam := r.URL.Query().Get("filter")
		if filterParam == "latest-per-session" {
			// Apply session-based deduplication filter
			snapshots = cluster.FilterMostRecentSnapshotsPerSessionWithIndex(mycluster, snapshots, metadataIndex)
		}

		repoPath := strings.TrimSpace(mycluster.Conf.BackupResticRepository)
		if mycluster.ResticManager != nil {
			managerPath := strings.TrimSpace(mycluster.ResticManager.GetRepoPath())
			if managerPath != "" {
				repoPath = managerPath
			}
		}

		responses := make([]resticSnapshotResponse, 0, len(snapshots))
		for i := range snapshots {
			snap := snapshots[i]
			statusString := mycluster.GetSnapshotMetadataStatusString(snap.Id)
			metadataReady := mycluster.IsSnapshotMetadataReady(snap.Id)
			metadata := metadataIndex[snap.Id]
			if metadata == nil {
				metadata = mycluster.SummarizeSnapshotMetadata(&snap)
			}
			responses = append(responses, resticSnapshotResponse{
				BackupSnapshot: snap,
				Metadata:       metadata,
				MetadataReady:  metadataReady,
				MetadataStatus: statusString,
				MetadataError:  mycluster.GetSnapshotMetadataError(snap.Id),
			})
		}

		e := json.NewEncoder(w)
		e.SetIndent("", "\t")
		format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
		if format == "legacy" {
			err := e.Encode(responses)
			if err != nil {
				http.Error(w, "Encoding error", http.StatusInternalServerError)
				return
			}
			return
		}

		response := resticSnapshotsResponse{
			RepoPath:  repoPath,
			Stats:     mycluster.GetSnapshotStats(),
			Snapshots: responses,
		}

		err := e.Encode(response)
		if err != nil {
			http.Error(w, "Encoding error", http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxClusterBackupStats handles the retrieval of backup stats for a given cluster.
// @Summary Retrieve backup stats for a specific cluster
// @Description This endpoint retrieves the backup stats for the specified cluster.
// @Tags ClusterRestic
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {array} backupmgr.BackupStat "List of backups"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/restic/stats [get]
func (repman *ReplicationManager) handlerMuxClusterSnapshotStat(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		e := json.NewEncoder(w)
		e.SetIndent("", "\t")
		err := e.Encode(mycluster.GetSnapshotStats())
		if err != nil {
			http.Error(w, "Encoding error", http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// withResticCluster is a helper function to handle requests that require a restic-enabled cluster.
// It checks for cluster existence, ACL validity, and restic backup enablement before invoking the provided handler.
// If any checks fail, it responds with the appropriate HTTP error.
// Parameters:
// - w: http.ResponseWriter to write the response.
// - r: *http.Request representing the incoming request.
// - mustEnabled: bool indicating if restic backup must be enabled.
// - handler: function to handle the request if all checks pass. It receives the cluster and URL variables as parameters.
func (repman *ReplicationManager) withResticCluster(
	w http.ResponseWriter,
	r *http.Request,
	mustEnabled bool,
	handler func(cluster *cluster.Cluster, vars map[string]string),
) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	vars := mux.Vars(r)

	cluster := repman.getClusterByName(vars["clusterName"])
	if cluster == nil {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}

	if valid, _ := repman.IsValidClusterACL(r, cluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}

	if mustEnabled && !cluster.Conf.BackupRestic {
		http.Error(w, "Restic backup not enabled", http.StatusInternalServerError)
		return
	}

	handler(cluster, vars)
}

// handlerMuxResticRestoreConfig handles the HTTP request to restore the restic config for a given cluster.
// @Summary Restore Restic Config
// @Description Restores the restic config for the specified cluster.
// @Tags ClusterRestic
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param force path string true "Force Restore" Enum(force, noforce) default(noforce)
// @Success 200 {string} string "Restic config restore done"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/restic/restore-config/{force} [post]
func (repman *ReplicationManager) handlerMuxResticRestoreConfig(w http.ResponseWriter, r *http.Request) {
	repman.withResticCluster(w, r, true, func(mycluster *cluster.Cluster, vars map[string]string) {
		var force bool
		if vars["force"] == "force" {
			force = true
		}

		err := mycluster.RestoreResticConfig(force)
		if err != nil {
			http.Error(w, "Error restoring restic config: "+err.Error(), http.StatusInternalServerError)
			return
		}

		w.WriteHeader(http.StatusOK)
		w.Write([]byte("Restic config restore done"))
	})
}

// handlerMuxResticFetch handles the HTTP request to fetch the restic snapshots for a given cluster.
// @Summary Fetch Restic Snapshots
// @Description Fetches the restic backup for the specified cluster.
// @Tags ClusterRestic
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Restic snapshots fetch queued"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/restic/fetch [post]
func (repman *ReplicationManager) handlerMuxResticFetch(w http.ResponseWriter, r *http.Request) {
	repman.withResticCluster(w, r, true, func(mycluster *cluster.Cluster, vars map[string]string) {

		mycluster.ResticFetchRepo()

		w.WriteHeader(http.StatusOK)
		w.Write([]byte("Restic snapshots fetch queued"))
	})
}

// handlerMuxResticPurge handles the HTTP request to purge the restic repo for a given cluster.
// @Summary Purge Restic Backup
// @Description Purges the restic backup for the specified cluster.
// @Description Required grant: db-backup
// @Tags ClusterRestic
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param snapshotID path string true "Snapshot ID"
// @Param dry_run query bool false "Dry run restic purge"
// @Success 200 {string} string "Restic repository purged"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/restic/purge/{snapshotID} [post]
func (repman *ReplicationManager) handlerMuxResticPurge(w http.ResponseWriter, r *http.Request) {
	// the policy purge applies to the attached archive, a plugin's included (#2091): only one
	// snapshot's deletion needs restic
	repman.withResticCluster(w, r, false, func(mycluster *cluster.Cluster, vars map[string]string) {
		if vars["snapshotID"] != "policy" && !mycluster.Conf.BackupRestic {
			http.Error(w, "Restic backup not enabled", http.StatusInternalServerError)
			return
		}
		dryRun := false
		if value := strings.TrimSpace(r.URL.Query().Get("dry_run")); value != "" {
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				http.Error(w, "Invalid dry_run value: "+value, http.StatusBadRequest)
				return
			}
			dryRun = parsed
		}

		if vars["snapshotID"] == "" {
			http.Error(w, "No snapshot ID provided, please provide one or use 'policy' to purge according to policy", http.StatusInternalServerError)
			return
		}
		if vars["snapshotID"] == "policy" {
			err := mycluster.ResticPurgeRepoWithOptions(true, dryRun)
			if err != nil {
				http.Error(w, "Error purging restic repo: "+err.Error(), http.StatusInternalServerError)
				return
			}
		} else {
			err := mycluster.ResticPurgeSnapshotWithOptions(vars["snapshotID"], true, dryRun)
			if err != nil {
				http.Error(w, "Error adding purge task: "+err.Error(), http.StatusInternalServerError)
				return
			}
		}

		w.WriteHeader(http.StatusOK)
		w.Write([]byte("Restic repository purged"))
	})
}

// handlerMuxResticUnlock handles the HTTP request to unlock restic repo for a given cluster.
// @Summary Unlock Restic Repository
// @Description Unlocks the restic repository for the specified cluster.
// @Tags ClusterRestic
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Restic repository unlocked"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/restic/unlock [post]
func (repman *ReplicationManager) handlerMuxResticUnlock(w http.ResponseWriter, r *http.Request) {
	repman.withResticCluster(w, r, true, func(mycluster *cluster.Cluster, vars map[string]string) {

		mycluster.ResticUnlockRepo()

		w.WriteHeader(http.StatusOK)
		w.Write([]byte("Restic repository unlocked"))
	})
}

// handlerMuxResticInitRepo handles the HTTP request to init restic repo for a given cluster.
// @Summary Init Restic Repository
// @Description Inits the restic repository for the specified cluster.
// @Tags ClusterRestic
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param force path string false "Force init" Enums(force)
// @Param body body backupmgr.ResticInitOption false "Init options"
// @Success 200 {string} string "Restic repository initialized"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/restic/init [post]
// @Router /api/clusters/{clusterName}/restic/init/{force} [post]
func (repman *ReplicationManager) handlerMuxResticInitRepo(w http.ResponseWriter, r *http.Request) {
	repman.withResticCluster(w, r, true, func(mycluster *cluster.Cluster, vars map[string]string) {
		var force bool
		if vars["force"] == "force" {
			force = true
		}

		var initOptions backupmgr.ResticInitOption
		if err := json.NewDecoder(r.Body).Decode(&initOptions); err != nil && err != io.EOF {
			http.Error(w, "Error decoding request body: "+err.Error(), http.StatusBadRequest)
			return
		}
		initOptions.Force = force

		err := mycluster.ResticInitRepoWithOptions(initOptions)
		if err != nil {
			http.Error(w, "Error initializing restic repository: "+err.Error(), http.StatusInternalServerError)
			return
		}

		if effectivePrefix, ok := mycluster.ResticS3EffectivePrefixForInit(); ok {
			mycluster.Conf.BackupResticAwsPrefix = effectivePrefix
			if err := mycluster.ReloadResticEnv(); err != nil {
				mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModRestic, config.LvlWarn,
					"Restic env reload failed after init prefix update: %s", err)
			}
			mycluster.ConfigManager.SaveConfig(mycluster, false)
		}

		w.WriteHeader(http.StatusOK)
		w.Write([]byte("Restic repository initialized"))
	})
}

// handlerMuxResticCopy handles the HTTP request to queue a repository copy task.
// @Summary Copy Restic Repository
// @Description Copies snapshots from a source repository into the cluster's configured Restic repository.
// @Tags ClusterRestic
// @Accept json
// @Produce plain
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param body body backupmgr.ResticCopyOption true "Copy options"
// @Success 200 {string} string "Restic repository copy queued"
// @Failure 400 {string} string "Invalid payload or guardrail rejection"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/restic/copy [post]
func (repman *ReplicationManager) handlerMuxResticCopy(w http.ResponseWriter, r *http.Request) {
	repman.withResticCluster(w, r, true, func(mycluster *cluster.Cluster, vars map[string]string) {
		var opt backupmgr.ResticCopyOption
		if err := json.NewDecoder(r.Body).Decode(&opt); err != nil && err != io.EOF {
			http.Error(w, "Error decoding request body: "+err.Error(), http.StatusBadRequest)
			return
		}

		if err := mycluster.ResticCopyRepoWithOptions(opt); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		w.WriteHeader(http.StatusOK)
		w.Write([]byte("Restic repository copy queued"))
	})
}

// handlerMuxResticWipeRepo executes a destructive wipe of the restic repository for a cluster.
// This endpoint is execute-only: confirm=false (or omitted) returns HTTP 400. Use
// POST /restic/check-config for the non-destructive preview that returns repo_path, backend,
// is_s3_empty_prefix, can_wipe, and wipe_message.
//
// The handler enforces GrantDBBackup directly so that a generic /restic grant alone
// cannot authorize this destructive operation — URL-based ACL fallback is intentionally bypassed.
// @Summary Wipe Restic Repository
// @Description Execute-only destructive repository wipe. Requires confirm=true and typed_target_confirm matching the server-computed repo_path. Use POST /restic/check-config to obtain the preview/target before calling this endpoint.
// @Tags ClusterRestic
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param body body backupmgr.ResticWipeOption true "Wipe payload (confirm=true, typed_target_confirm, allow_empty_prefix)"
// @Success 200 {object} map[string]string "Repository wiped successfully"
// @Failure 400 {object} map[string]string "Invalid payload, missing confirmation, or guardrail rejection"
// @Failure 403 {string} string "No valid ACL or insufficient grant (db-backup required)"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/restic/wipe [post]
func (repman *ReplicationManager) handlerMuxResticWipeRepo(w http.ResponseWriter, r *http.Request) {
	repman.withResticCluster(w, r, true, func(mycluster *cluster.Cluster, vars map[string]string) {
		// Enforce GrantDBBackup explicitly: URL-based ACL matching falls back to the
		// generic /restic rule (GrantClusterProcess) via hierarchical pattern matching,
		// which would allow users without backup permissions to wipe the repository.
		if u, ok := repman.requestACLUser(r, mycluster); !ok || !u.Grants[config.GrantDBBackup] {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		var opt backupmgr.ResticWipeOption
		if err := json.NewDecoder(r.Body).Decode(&opt); err != nil && err != io.EOF {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "invalid request body: " + err.Error()})
			return
		}

		w.Header().Set("Content-Type", "application/json")

		if !opt.Confirm {
			// Execute-only: reject preview mode. Use POST /restic/check-config instead.
			repoPath := ""
			if mycluster.ResticManager != nil {
				repoPath = mycluster.ResticManager.GetRepoPath()
			}
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"message":   "This endpoint is execute-only (confirm=true required). Use POST /restic/check-config for a non-destructive preview.",
				"repo_path": repoPath,
			})
			return
		}

		// Execute mode: validate confirmation and wipe.
		if err := mycluster.ResticWipeRepoWithOptions(opt); err != nil {
			preview := mycluster.ResticWipePreview()
			preview.CanWipe = false
			preview.Message = err.Error()
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(preview)
			return
		}

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]string{"message": "Repository wiped successfully."})
	})
}

// handlerMuxResticCreateBucket handles the HTTP request to create the S3 bucket
// backing the cluster's saved Restic S3 configuration, if it does not already
// exist.
//
// This action is scoped to Restic-managed S3 repositories: it resolves the
// saved S3 target via cluster/config logic (not active ResticManager runtime
// state), so it also works when S3 is not the active repository type, or when
// backup-restic is not yet enabled (pre-provisioning). It is not intended as a
// general S3 administration API.
//
// The handler enforces GrantDBBackup directly so that a generic /restic grant
// alone cannot authorize this remote storage mutation — URL-based ACL
// fallback is intentionally bypassed, matching handlerMuxResticWipeRepo.
// @Summary Create Restic S3 Bucket
// @Description Idempotently creates the S3 bucket for the cluster's saved Restic S3 configuration if missing. Returns created=false when the bucket already exists and is accessible.
// @Tags ClusterRestic
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {object} cluster.ResticEnsureBucketResult "Bucket created or already exists"
// @Failure 400 {object} map[string]string "Invalid request or non-S3 configuration"
// @Failure 403 {string} string "No valid ACL or insufficient grant (db-backup required)"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/restic/create-bucket [post]
func (repman *ReplicationManager) handlerMuxResticCreateBucket(w http.ResponseWriter, r *http.Request) {
	repman.withResticCluster(w, r, false, func(mycluster *cluster.Cluster, vars map[string]string) {
		// Enforce GrantDBBackup explicitly: URL-based ACL matching falls back to the
		// generic /restic rule (GrantClusterProcess) via hierarchical pattern matching,
		// which would allow users without backup permissions to mutate remote storage.
		if u, ok := repman.requestACLUser(r, mycluster); !ok || !u.Grants[config.GrantDBBackup] {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		w.Header().Set("Content-Type", "application/json")

		result, err := mycluster.ResticEnsureS3Bucket()
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(result)
	})
}

// handlerMuxResticCheckConfig handles the HTTP request to manually validate the restic
// repository configuration for a given cluster.
// @Summary Check Restic Repository Config
// @Description Validates the current restic repository configuration read-only. Returns ok, initialization_required, or error.
// @Tags ClusterRestic
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {object} backupmgr.ManualCheckResult "Repository check result"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/restic/check-config [post]
func (repman *ReplicationManager) handlerMuxResticCheckConfig(w http.ResponseWriter, r *http.Request) {
	repman.withResticCluster(w, r, true, func(mycluster *cluster.Cluster, vars map[string]string) {
		skipFetch := r.URL.Query().Get("skip_fetch") == "true"
		result := mycluster.ResticCheckConfigManual(skipFetch)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(result)
	})
}

// handlerMuxGetResticTaskQueue handles the HTTP request to get the restic task queue for a given cluster.
// @Summary Get Restic Task Queue
// @Description Gets the restic task queue for the specified cluster.
// @Tags ClusterRestic
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {array} backupmgr.ResticTask "Task queue fetched"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/restic/task-queue [get]
func (repman *ReplicationManager) handlerMuxGetResticTaskQueue(w http.ResponseWriter, r *http.Request) {
	repman.withResticCluster(w, r, false, func(mycluster *cluster.Cluster, vars map[string]string) {

		taskqueue, err := mycluster.ResticGetQueue()
		if err != nil {
			http.Error(w, "Error getting task queue :"+err.Error(), http.StatusInternalServerError)
			return
		}

		// Marshal provided interface into JSON structure
		taskqueueJSON, err := json.Marshal(taskqueue)
		if err != nil {
			http.Error(w, "Error marshalling task queue :"+err.Error(), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write(taskqueueJSON)
	})
}

// ResticCurrentTaskResponse wraps current task state and queue.
type ResticCurrentTaskResponse struct {
	CurrentTask *backupmgr.ResticTaskState `json:"current_task,omitempty"`
	Queue       []*backupmgr.ResticTask    `json:"queue"`
}

// handlerMuxGetResticCurrentTask handles the HTTP request to get current restic task state and queue.
// @Summary Get Restic Current Task
// @Description Gets the current restic task state and queue for the specified cluster.
// @Tags ClusterRestic
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {object} ResticCurrentTaskResponse "Current task and queue fetched. Progress fields are populated for backup tasks only."
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/restic/task-current [get]
func (repman *ReplicationManager) handlerMuxGetResticCurrentTask(w http.ResponseWriter, r *http.Request) {
	repman.withResticCluster(w, r, false, func(mycluster *cluster.Cluster, vars map[string]string) {
		taskqueue, err := mycluster.ResticGetQueue()
		if err != nil {
			http.Error(w, "Error getting task queue :"+err.Error(), http.StatusInternalServerError)
			return
		}

		var currentTask *backupmgr.ResticTaskState
		if mycluster.ResticManager != nil {
			currentTask = mycluster.ResticManager.GetCurrentTaskState()
		}

		response := ResticCurrentTaskResponse{
			CurrentTask: currentTask,
			Queue:       taskqueue,
		}

		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(response); err != nil {
			http.Error(w, "Error encoding current task response :"+err.Error(), http.StatusInternalServerError)
			return
		}
	})
}

// @Router /api/clusters/{clusterName}/restic/task-queue/resume [post]
func (repman *ReplicationManager) handlerMuxResticTaskQueueResume(w http.ResponseWriter, r *http.Request) {
	repman.withResticCluster(w, r, true, func(mycluster *cluster.Cluster, vars map[string]string) {

		mycluster.ResticRunQueue()

		w.WriteHeader(http.StatusOK)
		w.Write([]byte("Task queue resumed"))
	})
}

// @Router /api/clusters/{clusterName}/restic/task-queue/pause [post]
func (repman *ReplicationManager) handlerMuxResticTaskQueuePause(w http.ResponseWriter, r *http.Request) {
	repman.withResticCluster(w, r, false, func(mycluster *cluster.Cluster, vars map[string]string) {

		mycluster.ResticPauseQueue()

		w.WriteHeader(http.StatusOK)
		w.Write([]byte("Task queue paused"))
	})
}

// handlerMuxModifyResticTaskQueue handles the HTTP request to modify the restic task queue for a given cluster.
// @Summary Modify Restic Task Queue
// @Description	Modify the restic task queue for the specified cluster.
// @Tags ClusterRestic
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param moveType path backupmgr.MoveType true "Move Type"
// @Param taskID path string true "Task ID"
// @Param afterID path string false "After ID"
// @Success 200 {string} string "Task queue modified"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/restic/task-queue/move/{moveType}/{taskID} [post]
// @Router /api/clusters/{clusterName}/restic/task-queue/move/{moveType}/{taskID}/{afterID} [post]
func (repman *ReplicationManager) handlerMuxResticTaskQueueMove(w http.ResponseWriter, r *http.Request) {
	repman.withResticCluster(w, r, false, func(mycluster *cluster.Cluster, vars map[string]string) {
		moveType := vars["moveType"]
		var taskID, afterID int

		// Parse ID to int
		taskID, err := strconv.Atoi(vars["taskID"])
		if err != nil {
			http.Error(w, "Invalid taskID", http.StatusInternalServerError)
			return
		}

		if moveType == "after" {
			afterID, err = strconv.Atoi(vars["afterID"])
			if err != nil {
				http.Error(w, "Invalid afterID", http.StatusInternalServerError)
				return
			}
		}

		switch moveType {
		case "after", "first", "last":
			err := mycluster.ResticModifyQueue(moveType, taskID, afterID)
			if err != nil {
				http.Error(w, "Error modifying task queue :"+err.Error(), http.StatusInternalServerError)
				return
			}
		default:
			http.Error(w, "Invalid moveType. Must be one of: after, first, last", http.StatusInternalServerError)
			return
		}

		w.WriteHeader(http.StatusOK)
		w.Write([]byte("Task queue modified"))
	})
}

// handlerMuxCancelResticTask handles the HTTP request to cancel a restic task for a given cluster.
// @Summary Cancel Restic Task
// @Description	Cancel the specified restic task for the specified cluster.
// @Tags ClusterRestic
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param taskID path string true "Task ID"
// @Success 200 {string} string "Task cancelled"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/restic/task-queue/cancel/{taskID} [post]
func (repman *ReplicationManager) handlerMuxCancelResticTask(w http.ResponseWriter, r *http.Request) {
	repman.withResticCluster(w, r, false, func(mycluster *cluster.Cluster, vars map[string]string) {

		taskID, err := strconv.Atoi(vars["taskID"])
		if err != nil {
			http.Error(w, "Invalid taskID", http.StatusInternalServerError)
			return
		}

		err = mycluster.ResticCancelTask(taskID)
		if err != nil {
			http.Error(w, "Error cancelling task :"+err.Error(), http.StatusInternalServerError)
			return
		}

		w.WriteHeader(http.StatusOK)
		w.Write([]byte("Task cancelled"))
	})
}

// handlerMuxResetResticTaskQueue handles the HTTP request to reset the restic task queue for a given cluster.
// @Summary Reset Restic Task Queue
// @Description	Empty the restic task queue for the specified cluster.
// @Tags ClusterRestic
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Task queue reset"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/restic/task-queue/reset [get]
func (repman *ReplicationManager) handlerMuxResetResticTaskQueue(w http.ResponseWriter, r *http.Request) {
	repman.withResticCluster(w, r, false, func(mycluster *cluster.Cluster, vars map[string]string) {

		err := mycluster.ResticClearQueue()
		if err != nil {
			http.Error(w, "Error clearing task queue :"+err.Error(), http.StatusInternalServerError)
			return
		}

		w.WriteHeader(http.StatusOK)
		w.Write([]byte("Task queue cleared"))
	})
}

type MeetAlertMessage struct {
	Fields  log.Fields `json:"fields" swaggerignore:"true"`
	Message string     `json:"message"`
}

// handlerMuxSendCloud18Alert handles the HTTP request to send a cloud18 alert for a given cluster.
// @Summary Send Cloud18 Alert
// @Description	Send a cloud18 alert for the specified cluster.
// @Tags Cloud18
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param hooktype path string true "Hook Type" Enums(cloud18, slack)
// @Param body body MeetAlertMessage true "Alert Message"
// @Success 200 {string} string "Task queue reset"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/send-alert/{hooktype} [post]
func (repman *ReplicationManager) handlerMuxSendAlert(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	hooktype := vars["hooktype"]

	if hooktype == "" {
		http.Error(w, "No hook type", http.StatusInternalServerError)
		return
	}

	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		var post MeetAlertMessage
		//decode request into post struct
		err := json.NewDecoder(r.Body).Decode(&post)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, "Error in request")
			return
		}

		if !mycluster.SendAlertHookMessage(hooktype, post.Fields, post.Message) {
			http.Error(w, "No slack hook", http.StatusInternalServerError)
			return
		}

		w.WriteHeader(http.StatusOK)
		w.Write([]byte("Message sent via logrus"))
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxClusterHealth handles the HTTP request to retrieve the status of a specified cluster.
// @Summary Get Cluster Health
// @Description	Get the health status of the specified cluster.
// @Tags ClusterHealth
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {object} peer.PeerHealth "Cluster health fetched"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/health [get]
func (repman *ReplicationManager) handlerMuxClusterHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		w.WriteHeader(http.StatusOK)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(mycluster.GetPeerHealth())
	} else {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, "No cluster found:"+vars["clusterName"])
	}
}

// handlerMuxReseedFromParent handles the HTTP request to reseed a cluster from its parent cluster.
// @Summary Reseed from Parent Cluster
// @Description Reseed the specified cluster from its parent cluster.
// @Tags ClusterReplication
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Reseed from parent queued"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/staging-reseed-from-parent [post]
func (repman *ReplicationManager) handlerMuxReseedFromParent(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	var strUser string
	var valid bool
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, strUser = repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		if mycluster.Conf.ReplicationMultisourceHeadClusters == "" {
			http.Error(w, "No multisource cluster", http.StatusInternalServerError)
			return
		}

		pcluster := repman.GetParentClusterFromReplicationSource(mycluster.Conf.ReplicationMultisourceHeadClusters)
		if pcluster == nil {
			http.Error(w, "No parent cluster", http.StatusInternalServerError)
			return
		}

		if !pcluster.IsURLPassACL(strUser, strings.Replace(r.URL.Path, "/"+mycluster.Name+"/", "/"+pcluster.Name+"/", 1), true) {
			http.Error(w, "No valid ACL in parent cluster", http.StatusForbidden)
			return
		}

		go func() {
			if err := mycluster.SeedFromParent(pcluster); err != nil {
				mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Reseed from parent cluster %s: %s", pcluster.Name, err)
			}
		}()

		w.WriteHeader(http.StatusOK)
		w.Write([]byte("Reseed from parent queued"))
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxServersPortRegenerateConfig handles the HTTP request to regenerate the configuration of a specific server port within a cluster.
// @Summary Get server port configuration
// @Description Retrieves the configuration of a specified server port within a cluster.
// @Tags Database
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Configuration regenerated successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster" or "No server"
// @Router /api/clusters/{clusterName}/settings/actions/generate-configs/{servertype} [get]
func (repman *ReplicationManager) handlerMuxClusterRegenerateConfigs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		vars["servertype"] = strings.ToLower(vars["servertype"])
		if vars["servertype"] == "db" {
			if len(mycluster.Servers) > 0 {
				mycluster.SetConfigRefreshCookie()
			} else {
				http.Error(w, "No server", http.StatusInternalServerError)
				return
			}
		} else if vars["servertype"] == "proxy" {
			if len(mycluster.Proxies) > 0 {
				for _, prx := range mycluster.Proxies {
					if prx != nil {
						prx.GetProxyConfig()
					} else {
						http.Error(w, "No server", http.StatusInternalServerError)
						return
					}
				}
			}
		} else {
			http.Error(w, "No valid type", http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
	}
}

// handlerMuxClusterVariablesPreserve handles the HTTP request to preserve or unpreserve a variable for a given cluster.
// @Summary Preserve or unpreserve a variable
// @Description Preserves or unpreserves a variable for the specified cluster.
// @Tags Database
// @Accept json
// @Produce json
// @Param clusterName path string true "Cluster Name"
// @Param variableName path string true "Variable Name"
// @Param preserve path string true "Preserve or unpreserve" Enums(true, false)
// @Success 200 {string} string "Variable preserved successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/settings/actions/preserve-variable/{variableName}/{preserve} [get]
func (repman *ReplicationManager) handlerMuxClusterVariablesPreserve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		if vars["variableName"] == "" {
			http.Error(w, "Variable name can not be empty", http.StatusInternalServerError)
			return
		} else if strings.HasPrefix(vars["variableName"], "optimizer_switch") {
			http.Error(w, "Can not preserve 'optimizer_switch'. Use db-tags instead", http.StatusInternalServerError)
			return
		}

		var preserve bool
		var response string
		if strings.ToUpper(vars["preserve"]) == "TRUE" {
			preserve = true
			response = "Variable preserved successfully"
		} else if strings.ToUpper(vars["preserve"]) == "FALSE" {
			preserve = false
			response = "Variable unpreserved successfully"
		} else {
			http.Error(w, "No valid preserve key", http.StatusInternalServerError)
			return
		}

		mycluster.PreserveVariable(vars["variableName"], preserve)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(response))

	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxApps returns the apps of a cluster, secrets masked.
// @Summary Retrieve the apps of a cluster
// @Description Lists the apps of the cluster, with their deployment secrets masked. Any user of the cluster reads it.
// @Tags ClusterTopology
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {array} cluster.AppAPIView "List of apps"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/topology/apps [get]
func (repman *ReplicationManager) handlerMuxApps(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		// GetAppsCopy() snapshots the slice under cluster.Lock() (cluster.Apps
		// is reassigned wholesale elsewhere under that same lock), and
		// GetAppAPIView() snapshots each app under its own lock -- so this
		// never hands encoding/json a live *App the way the previous
		// json.MarshalIndent(mycluster.Apps, ...) did. Deployment/appDbPass
		// redaction is baked into GetAppAPIView() itself now, so no sjson
		// post-processing is needed here.
		appsSnapshot := mycluster.GetAppsCopy()
		views := make([]*cluster.AppAPIView, 0, len(appsSnapshot))
		for _, a := range appsSnapshot {
			if a != nil {
				views = append(views, a.GetAppAPIView())
			}
		}

		apps, err := json.MarshalIndent(views, "", "\t")
		if err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API Error encoding JSON: %v", err)
			http.Error(w, "Encoding error", http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, err = w.Write(apps)
		if err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API Error writing response: %v", err)
			http.Error(w, "Error writing response", http.StatusInternalServerError)
			return
		}
	} else {

		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

type DockerRegistryLoginForm struct {
	IsPrivate bool   `json:"private"`  // true if private registry, false if public
	Update    bool   `json:"update"`   // true if updating existing credentials, false if new credentials
	AuthType  string `json:"authType"` // "password" or "token"
	URL       string `json:"url"`
	Username  string `json:"username"`
	Password  string `json:"password"`
	Template  string `json:"template"` // Optional template for the registry, e.g., "docker.io" or "quay.io"
	// MonitorOnly: add a monitor-only app (#2209), without image nor template: the explicit
	// opt-in, an add without image nor template and without it is refused.
	MonitorOnly bool `json:"monitorOnly"`
}

// handlerDockerRegistryConnect handles the HTTP request to login to a Docker registry.
// @Summary Docker Registry Login
// @Description Logs in to a Docker registry using the provided credentials.
// @Tags Docker
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param body body DockerRegistryLoginForm true "Docker Registry Login Form"
// @Success 200 {string} string "Docker registry login successful"
// @Failure 400 {string} string "Error decoding request body"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Error creating request" or "Error making request to Docker registry" or "Docker registry login failed"
// @Router /api/clusters/{clusterName}/docker/actions/registry-connect [post]
func (repman *ReplicationManager) handlerDockerRegistryConnect(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		// URL parse registry get host and port
		var body DockerRegistryLoginForm
		err := json.NewDecoder(r.Body).Decode(&body)
		if err != nil {
			http.Error(w, "Error decoding request body: "+err.Error(), http.StatusBadRequest)
			return
		}

		if body.AuthType != "password" && body.AuthType != "token" {
			http.Error(w, "Invalid auth type, must be 'password' or 'token'", http.StatusBadRequest)
			return
		}

		if body.URL == "" || body.Username == "" {
			http.Error(w, "URL and Username must be provided", http.StatusBadRequest)
			return
		}

		req, err := http.NewRequest("GET", body.URL, nil)
		if err != nil {
			http.Error(w, "Error creating request: "+err.Error(), http.StatusInternalServerError)
			return
		}

		if body.AuthType == "password" {
			req.SetBasicAuth(body.Username, body.Password)
		} else if body.AuthType == "token" {
			req.Header.Set("Authorization", "Bearer "+body.Password)
		}

		client := &http.Client{Transport: &http.Transport{
			// Allow insecure connections for testing purposes
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		}}

		resp, err := client.Do(req)
		if err != nil {
			http.Error(w, "Error making request to Docker registry: "+err.Error(), http.StatusInternalServerError)
			return
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			bodyBytes, _ := io.ReadAll(resp.Body)
			http.Error(w, fmt.Sprintf("Docker registry login failed: %s - %s", resp.Status, string(bodyBytes)), resp.StatusCode)
			return
		}

		// If we reach here, the login was successful
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Docker registry login successful for %s", body.URL)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("Docker registry login successful"))
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerDockerImageFilesystemDir handles the HTTP request to list files in a directory of a Docker image.
// @Summary List Files in Docker Image Directory
// @Description Lists files in a specified directory of a Docker image.
// @Tags Docker
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param imageRef path string true "Docker Image Reference"
// @Success 200 {object} treehelper.FileTreeCache "List of files in the directory"
// @Failure 400 {string} string "Image reference or source directory not provided"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Error listing files in image directory" or "Error encoding JSON"
// @Router /api/clusters/{clusterName}/docker/browse/{imageRef} [get]
func (repman *ReplicationManager) handlerDockerImageFilesystemDir(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		imageRef := strings.TrimSpace(vars["imageRef"])
		if imageRef == "" {
			http.Error(w, "Image reference not provided", http.StatusBadRequest)
			return
		}

		cacheDir := filepath.Join(mycluster.WorkingDir, ".cache", "docker", "images")
		results, err := dockerhelper.GetFileTreeCache(cacheDir, imageRef)
		if err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error listing files in image directory: %v", err)
			http.Error(w, "Error listing files in image directory: "+err.Error(), http.StatusInternalServerError)
			return
		}

		// Write the JSON response
		w.Header().Set("Content-Type", "application/json")
		encoder := json.NewEncoder(w)
		encoder.SetIndent("", "\t") // Pretty print
		if err := encoder.Encode(results); err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error encoding JSON: %v", err)
			http.Error(w, "Error encoding JSON: "+err.Error(), http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxClusterGatewayServiceNodes handles the HTTP request to retrieve the gateway nodes of a cluster.
// @Summary Get Cluster Gateway Nodes
// @Description Retrieves the gateway nodes of the specified cluster.
// @Tags ClusterGateway
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {array} string "List of gateway nodes"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster" or "Error getting gateway nodes
// @Router /api/clusters/{clusterName}/opensvc-gateway [get]
func (repman *ReplicationManager) handlerMuxClusterGatewayServiceNodes(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		svc := mycluster.OpenSVCConnect()
		var nodes []string
		for _, gwRef := range mycluster.Conf.GatewayServices() { // #1873: every gateway
			gwNodes, err := svc.GetServiceNodeFromState(gwRef)
			if err != nil {
				mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error getting gateway nodes: %v", err)
				http.Error(w, "Error getting gateway nodes: "+err.Error(), http.StatusInternalServerError)
				return
			}
			nodes = append(nodes, gwNodes...)
		}

		// Marshal provided interface into JSON structure
		nodesJSON, err := json.Marshal(nodes)
		if err != nil {
			http.Error(w, "Error marshalling nodes: "+err.Error(), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, err = w.Write(nodesJSON)
		if err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API Error writing response: %v", err)
			http.Error(w, "Error writing response: "+err.Error(), http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxClusterOpenSVCDaemonStatus handles the HTTP request to retrieve the OpenSVC daemon status of a cluster.
// @Summary Get OpenSVC Daemon Status
// @Description Retrieves the OpenSVC daemon status of the specified cluster.
// @Tags ClusterGateway
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {array} opensvc.DaemonNodeStats "OpenSVC daemon status fetched"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster" or "Error getting OpenSVC stats"
// @Router /api/clusters/{clusterName}/opensvc-stats [get]
func (repman *ReplicationManager) handlerMuxClusterOpenSVCDaemonStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		stats, err := mycluster.GetOpenSVCStats()
		if err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error getting OpenSVC stats: %v", err)
			http.Error(w, "Error getting OpenSVC stats: "+err.Error(), http.StatusInternalServerError)
			return
		}

		// Marshal provided interface into JSON structure
		statsJSON, err := json.Marshal(stats)
		if err != nil {
			http.Error(w, "Error marshalling stats: "+err.Error(), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, err = w.Write(statsJSON)
		if err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API Error writing response: %v", err)
			http.Error(w, "Error writing response: "+err.Error(), http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxClusterOpenSVCPoolList handles the HTTP request to retrieve the OpenSVC pool list of a cluster.
// @Summary Get OpenSVC Pool List
// @Description Retrieves the OpenSVC storage pool names of the specified cluster.
// @Tags ClusterGateway
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {array} PoolOption "OpenSVC pool list fetched"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster" or "Error getting OpenSVC pool list"
// @Router /api/clusters/{clusterName}/opensvc-pools [get]
func (repman *ReplicationManager) handlerMuxClusterOpenSVCPoolList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		pools, err := mycluster.OpenSVCGetPoolInfoList()
		if err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error getting OpenSVC pool list: %s", err)
			http.Error(w, "Error getting OpenSVC pool list: "+err.Error(), http.StatusInternalServerError)
			return
		}

		options := make([]PoolOption, 0, len(pools))
		for _, pool := range pools {
			if pool.Name == "" {
				continue
			}
			options = append(options, PoolOption{Value: pool.Name, Name: pool.Name, Shared: pool.Shared})
		}

		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(options); err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API Error writing response: %s", err)
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxClusterKubeStorageClassList lists the Kubernetes cluster's
// available StorageClasses, for the provisioning GUI's storage-class
// dropdown (prov-kube-storage-class) -- Kubernetes' equivalent of
// handlerMuxClusterOpenSVCPoolList's disk-pool list.
// @Summary List available Kubernetes StorageClasses
// @Description Lists the Kubernetes cluster's available StorageClasses.
// @Tags Database
// @Param clusterName path string true "Cluster Name"
// @Success 200 {array} PoolOption "Kubernetes StorageClass list fetched"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster" or "Error getting Kubernetes storage class list"
// @Router /api/clusters/{clusterName}/kube-storage-classes [get]
func (repman *ReplicationManager) handlerMuxClusterKubeStorageClassList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		names, err := mycluster.K8SGetStorageClasses()
		if err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error getting Kubernetes storage class list: %s", err)
			http.Error(w, "Error getting Kubernetes storage class list: "+err.Error(), http.StatusInternalServerError)
			return
		}

		options := make([]PoolOption, 0, len(names))
		for _, name := range names {
			options = append(options, PoolOption{Value: name, Name: name})
		}

		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(options); err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API Error writing response: %s", err)
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxClusterIsInErrorState handles the HTTP request to check if a cluster is in an error state.
// @Summary Check if Cluster is in Error State
// @Description Checks if the specified cluster is in an error state.
// @Tags ClusterHealth
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param state path string true "State to check"
// @Success 200 {string} string "true" or "false"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/is-in-errstate/{errstate} [get]
func (repman *ReplicationManager) handlerMuxClusterIsInErrState(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])

	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		isInErrorState := mycluster.IsInErrorState(vars["state"], "")
		w.WriteHeader(http.StatusOK)
		_, err := w.Write([]byte(fmt.Sprintf("%t", isInErrorState)))
		if err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API Error writing response: %v", err)
			http.Error(w, "Error writing response: "+err.Error(), http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxClusterCheckLogLevel handles the HTTP request to check if a specific log level is enabled for a given task in a cluster.
// @Summary Check Cluster Log Level
// @Description Checks if a specific log level is enabled for a given task in the specified cluster.
// @Tags ClusterLogging
// @Produce json
// @Param clusterName path string true "Cluster Name"
// @Param task path config.TaskName true "Task Name"
// @Param level path LogLevelEnum true "Log Level"
// @Success 200 {string} string "true" or "false"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/jobs-log-level/{task}/{level} [get]
func (repman *ReplicationManager) handlerMuxClusterCheckJobLogLevel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		var mod int
		level := vars["level"]
		task := vars["task"]
		switch task {
		case "auditlog":
			mod = config.ConstLogModDbAudit
		case "errorlog", "sqlerrorlog":
			mod = config.ConstLogModDbErrors
		case "slowquery":
			mod = config.ConstLogModDbSlowquery
		case "optimize":
			mod = config.ConstLogModDbOptimize
		case "mariabackup", "xtrabackup", "reseedxtrabackup", "reseedmariabackup", "flashbackxtrabackup", "flashbackmariadbackup", "reseedmysqldump", "flashbackmysqldump":
			mod = config.ConstLogModBackupStream
		default:
			mod = config.ConstLogModTask
		}

		if mycluster.Conf.IsEligibleForPrinting(mod, level) {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("true"))
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("false"))
		}
		return
	} else {
		http.Error(w, "No cluster", http.StatusInternalServerError)
	}
}

// handlerMuxGetPreservedVarsCnf retrieves the content of the preserved variables CNF file
// @Summary Get preserved variables CNF content
// @Description This endpoint retrieves the content of the preserved_variables.cnf file from the cluster's working directory
// @Tags ClusterSettings
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {object} map[string]string "CNF file content in JSON format with 'content' key"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "File not found"
// @Failure 500 {string} string "Error reading file"
// @Router /api/clusters/{clusterName}/settings/preserved-variables-cnf [get]
func (repman *ReplicationManager) handlerMuxGetPreservedVarsCnf(w http.ResponseWriter, r *http.Request) {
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

	// Read the preserved variables CNF content using cluster method
	content, err := mycluster.GetPreservedVarsCnfContent()
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		http.Error(w, fmt.Sprintf("Error reading preserved variables file: %v", err), http.StatusInternalServerError)
		return
	}

	// Return JSON response with content
	response := map[string]string{
		"content": content,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(response)
}

// PreservedVarsCnfRequest represents the request body for saving preserved variables CNF
type PreservedVarsCnfRequest struct {
	Content string `json:"content"`
}

// handlerMuxSavePreservedVarsCnf saves the updated content to the preserved variables CNF file
// @Summary Save preserved variables CNF content
// @Description This endpoint saves the updated content to the preserved_variables.cnf file in the cluster's working directory
// @Tags ClusterSettings
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param body body PreservedVarsCnfRequest true "CNF file content"
// @Success 200 {string} string "Successfully saved preserved variables CNF"
// @Failure 403 {string} string "No valid ACL"
// @Failure 400 {string} string "Invalid request body"
// @Failure 500 {string} string "Error saving file"
// @Router /api/clusters/{clusterName}/settings/actions/save-preserved-variables-cnf [post]
func (repman *ReplicationManager) handlerMuxSavePreservedVarsCnf(w http.ResponseWriter, r *http.Request) {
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

	// Decode the request body
	var req PreservedVarsCnfRequest
	err := json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		http.Error(w, fmt.Sprintf("Invalid request body: %v", err), http.StatusBadRequest)
		return
	}

	// Write the content using cluster method
	err = mycluster.WritePreservedVarsCnfContent(req.Content)
	if err != nil {
		http.Error(w, fmt.Sprintf("Error saving preserved variables file: %v", err), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(fmt.Sprintf("Successfully saved preserved variables CNF to %s", mycluster.GetPreservedVarsPath())))
}

// handlerMuxSecurityRemediationPlan returns the remediation plan for all open
// security findings in a cluster.
//
// Each RemediationEntry has one or more RemediationFix items. Fix types:
//
//	add_tag      — add a compliance module tag (deploys .cnf + runs mariadb_command SQL)
//	drop_tag     — remove a compliance module tag (runs mariadb_default SQL)
//	fix_db_user  — named action on a database account; no raw SQL from client
//	cnf_template — suggested .cnf content to add to the compliance module (no tag yet)
//
// @Summary Get security remediation plan
// @Tags ClusterSecurity
// @Produce json
// @Param Authorization header string true "Bearer token"
// @Param clusterName path string true "Cluster name"
// @Success 200 {object} cluster.RemediationPlan
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "Cluster not found"
// @Router /api/clusters/{clusterName}/security/remediation-plan [get]
func (repman *ReplicationManager) handlerMuxSecurityRemediationPlan(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "Cluster not found", http.StatusNotFound)
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}
	plan := mycluster.GetRemediationPlan()
	data, err := json.Marshal(plan)
	if err != nil {
		http.Error(w, "Encoding error: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

// handlerMuxSecurityApplyFix applies a tag-based security remediation fix
// (add_tag or drop_tag).  The cluster's AddDBTag / DropDBTag mechanism deploys
// the compliance .cnf file to all servers and executes the embedded
// mariadb_command / mariadb_default SQL automatically — no direct SQL execution.
//
// Per-account findings (SEC0100, SEC0107, SEC0108) must be handled manually.
//
// @Summary Apply a tag-based security remediation fix
// @Tags ClusterSecurity
// @Accept json
// @Produce json
// @Param Authorization header string true "Bearer token"
// @Param clusterName path string true "Cluster name"
// @Param body body object true "{\"action\":\"add_tag\"|\"drop_tag\", \"tag\":\"<tag_name>\"}"
// @Success 200 {string} string "Fix applied"
// @Failure 400 {string} string "Bad request"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "Cluster not found"
// @Failure 500 {string} string "Execution error"
// @Router /api/clusters/{clusterName}/security/apply-fix [post]
func (repman *ReplicationManager) handlerMuxSecurityApplyFix(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "Cluster not found", http.StatusNotFound)
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}
	var req struct {
		Action string `json:"action"`
		Tag    string `json:"tag"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Action == "" {
		http.Error(w, `Body must be JSON with non-empty "action" and "tag" fields`, http.StatusBadRequest)
		return
	}
	if req.Tag == "" {
		http.Error(w, `"tag" field is required`, http.StatusBadRequest)
		return
	}
	if err := mycluster.ApplyRemediationTag(req.Action, req.Tag); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status":"ok"}`))
}

// handlerMuxSecurityFixState applies the automated remediation for a single SEC
// error key across all servers in the cluster.  No request body is required —
// the server knows exactly what to do for each supported code.
//
// Supported codes (AutoFixable=true in the remediation plan):
//
//	SEC0100 — ACCOUNT LOCK all no-password, non-socket accounts
//	SEC0102 — drop compliance tag with_sec_localinfile (SET GLOBAL local_infile=0)
//	SEC0104 — drop compliance tag with_log_general    (SET GLOBAL general_log=0)
//	SEC0107 — DROP all anonymous user accounts
//	SEC0113 — INSTALL SONAME 'simple_password_check'   (MariaDB 10.1+)
//	SEC0114 — INSTALL SONAME 'cracklib_password_check' (MariaDB 10.1+, requires cracklib OS lib)
//	SEC0115 — INSTALL SONAME 'password_reuse_check'    (MariaDB 10.7+)
//
// @Summary Apply automated fix for a security finding
// @Tags ClusterSecurity
// @Produce json
// @Param Authorization header string true "Bearer token"
// @Param clusterName path string true "Cluster name"
// @Param errKey path string true "SEC error key (e.g. SEC0102)"
// @Success 200 {string} string "Fix applied"
// @Failure 400 {string} string "No automated fix for this code"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "Cluster not found"
// @Failure 500 {string} string "Execution error"
// @Router /api/clusters/{clusterName}/security/fix-state/{errKey} [post]
func (repman *ReplicationManager) handlerMuxSecurityFixState(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "Cluster not found", http.StatusNotFound)
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}
	errKey := vars["errKey"]
	tag := r.URL.Query().Get("tag") // optional: selects among multiple fix options (e.g. SEC0113 pwdcheck)
	if err := mycluster.FixSecState(errKey, tag); err != nil {
		// FixSecState returns a specific error when the code has no automated fix.
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status":"ok"}`))
}

// s3ProviderRequest is the JSON request body for S3 provider add and modify operations.
// Unlike config.S3Provider, this struct exposes AccessKey and SecretKey so that
// handler code can accept credentials from the request without bypassing MarshalJSON.
type s3ProviderRequest struct {
	Name           string                  `json:"name"`
	ProviderSource config.S3ProviderSource `json:"providerSource"`
	ProviderApp    string                  `json:"providerApp,omitempty"`
	Endpoint       string                  `json:"endpoint,omitempty"`
	Region         string                  `json:"region,omitempty"`
	AccessKey      string                  `json:"accesskey,omitempty"`
	SecretKey      string                  `json:"secretkey,omitempty"`
	Cloud18SSO     bool                    `json:"cloud18Sso,omitempty"`
	RoleArn        string                  `json:"roleArn,omitempty"`
	Bucket         string                  `json:"bucket,omitempty"`
}

const s3ProviderRequestBodyMaxBytes int64 = 1 << 20 // 1 MiB

func decodeS3ProviderRequestBody(w http.ResponseWriter, r *http.Request, req *s3ProviderRequest) (bool, error) {
	r.Body = http.MaxBytesReader(w, r.Body, s3ProviderRequestBodyMaxBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return false, fmt.Errorf("request body too large (max %d bytes)", s3ProviderRequestBodyMaxBytes)
		}
		return false, fmt.Errorf("invalid request body: %w", err)
	}

	strictDec := json.NewDecoder(bytes.NewReader(body))
	strictDec.DisallowUnknownFields()
	if err := strictDec.Decode(req); err != nil {
		if strings.Contains(err.Error(), "unknown field") {
			compatDec := json.NewDecoder(bytes.NewReader(body))
			if compatErr := compatDec.Decode(req); compatErr != nil {
				return false, fmt.Errorf("invalid request body: %w", err)
			}
			var compatExtra any
			if compatErr := compatDec.Decode(&compatExtra); compatErr != io.EOF {
				return false, fmt.Errorf("invalid request body: unexpected trailing content")
			}
			return true, nil
		}
		return false, fmt.Errorf("invalid request body: %w", err)
	}

	// Reject trailing content after a single JSON payload.
	var extra any
	if err := strictDec.Decode(&extra); err != io.EOF {
		return false, fmt.Errorf("invalid request body: unexpected trailing content")
	}
	return false, nil
}

// s3ProviderResponse is the JSON read response struct for provider GET/list APIs.
// Product contract: stored credentials are never returned to the UI.
//   - AccessKey is intentionally omitted (even though product classifies it as
//     config/env, not a secret).
//   - SecretKey is represented as "****" when present to indicate configuration
//     without exposing credential material.
type s3ProviderResponse struct {
	Name           string                  `json:"name"`
	ProviderSource config.S3ProviderSource `json:"providerSource"`
	ProviderApp    string                  `json:"providerApp,omitempty"`
	Endpoint       string                  `json:"endpoint,omitempty"`
	Region         string                  `json:"region,omitempty"`
	SecretKey      string                  `json:"secretkey,omitempty"`
	Cloud18SSO     bool                    `json:"cloud18Sso,omitempty"`
	Bucket         string                  `json:"bucket,omitempty"`
}

// maskS3Provider builds a read-safe response from a provider:
// AccessKey omitted, SecretKey masked.
func maskS3Provider(p config.S3Provider) s3ProviderResponse {
	resp := s3ProviderResponse{
		Name:           p.Name,
		ProviderSource: p.ProviderSource,
		ProviderApp:    p.ProviderApp,
		Endpoint:       p.Endpoint,
		Region:         p.Region,
		Cloud18SSO:     p.Cloud18SSO,
		Bucket:         p.Bucket,
	}
	if p.SecretKey != "" {
		resp.SecretKey = "****"
	}
	return resp
}

// validateS3ProviderAPIRequest performs API-layer validation beyond model-level
// config.S3Provider.Validate():
//   - app mode: verifies ProviderApp host:port exists in cluster.AppS3Providers
//   - custom mode: requires non-empty AccessKey and SecretKey; validates Endpoint URL
func validateS3ProviderAPIRequest(p config.S3Provider, mycluster *cluster.Cluster) error {
	switch p.ProviderSource {
	case config.S3ProviderSourceApp:
		found := false
		for _, a := range mycluster.AppS3Providers {
			if a == p.ProviderApp {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("providerApp %q is not a known sibling app S3 provider", p.ProviderApp)
		}
	case config.S3ProviderSourceCustom:
		// a Cloud18 SSO provider holds no keys (they come from the instance's identity at the
		// storage's STS); p.Validate refuses keys on it
		if !p.Cloud18SSO && p.AccessKey == "" {
			return fmt.Errorf("accesskey is required for custom mode")
		}
		if !p.Cloud18SSO && p.SecretKey == "" {
			return fmt.Errorf("secretkey is required for custom mode")
		}
		u, err := url.ParseRequestURI(p.Endpoint)
		if err != nil {
			return fmt.Errorf("endpoint is not a valid URL: %v", err)
		}
		scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
		if scheme != "http" && scheme != "https" {
			return fmt.Errorf("endpoint must use http or https scheme")
		}
		if strings.TrimSpace(u.Host) == "" {
			return fmt.Errorf("endpoint must include a host")
		}
	}
	return nil
}

func logLegacyS3ProviderMethodUsage(mycluster *cluster.Cluster, routePath, method, preferredMethod string) {
	if strings.EqualFold(method, preferredMethod) {
		return
	}
	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
		"Deprecated S3 provider API method %s on %s (preferred: %s)", method, routePath, preferredMethod)
}

// handlerMuxClusterS3ProvidersGet lists all S3 providers for a cluster with secrets masked.
func (repman *ReplicationManager) handlerMuxClusterS3ProvidersGet(w http.ResponseWriter, r *http.Request) {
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
	providers := mycluster.GetS3ProvidersSnapshot()
	resp := make([]s3ProviderResponse, len(providers))
	for i, p := range providers {
		resp[i] = maskS3Provider(p)
	}
	w.Header().Set("Content-Type", "application/json")
	e := json.NewEncoder(w)
	e.SetIndent("", "\t")
	if err := e.Encode(resp); err != nil {
		http.Error(w, "Encoding error", http.StatusInternalServerError)
		return
	}
}

type s3ProviderCRUDHTTPResponse struct {
	statusCode int
	message    string
}

func executeS3ProviderCRUDTransaction(mycluster *cluster.Cluster, txn func() s3ProviderCRUDHTTPResponse) s3ProviderCRUDHTTPResponse {
	resp := s3ProviderCRUDHTTPResponse{statusCode: http.StatusInternalServerError, message: "Unhandled S3 provider CRUD transaction state"}
	_ = mycluster.WithS3ProviderCRUDLock(func() error {
		if txn == nil {
			return nil
		}
		resp = txn()
		return nil
	})
	return resp
}

func writeS3ProviderCRUDResponse(w http.ResponseWriter, resp s3ProviderCRUDHTTPResponse) {
	if resp.statusCode == 0 {
		resp.statusCode = http.StatusOK
	}
	if resp.message != "" {
		http.Error(w, resp.message, resp.statusCode)
		return
	}
	w.WriteHeader(resp.statusCode)
}

// handlerMuxClusterS3ProviderAdd validates and adds a new S3 provider to the cluster library.
func (repman *ReplicationManager) handlerMuxClusterS3ProviderAdd(w http.ResponseWriter, r *http.Request) {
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
	if mycluster.S3ProvidersPinned() {
		http.Error(w, "The S3 providers are set by a config file (s3-provider): change them there", http.StatusConflict)
		return
	}
	resp := executeS3ProviderCRUDTransaction(mycluster, func() s3ProviderCRUDHTTPResponse {
		var req s3ProviderRequest
		legacyUnknownFieldAccepted, err := decodeS3ProviderRequestBody(w, r, &req)
		if err != nil {
			return s3ProviderCRUDHTTPResponse{statusCode: http.StatusBadRequest, message: err.Error()}
		}
		if legacyUnknownFieldAccepted {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
				"Deprecated S3 provider add payload with unknown fields accepted for compatibility")
		}
		p := config.S3Provider{
			Name:           req.Name,
			ProviderSource: req.ProviderSource,
			ProviderApp:    req.ProviderApp,
			Endpoint:       req.Endpoint,
			Region:         req.Region,
			AccessKey:      req.AccessKey,
			SecretKey:      req.SecretKey,
			Cloud18SSO:     req.Cloud18SSO,
			RoleArn:        req.RoleArn,
			Bucket:         req.Bucket,
		}
		if err := p.Validate(); err != nil {
			return s3ProviderCRUDHTTPResponse{statusCode: http.StatusBadRequest, message: fmt.Sprintf("Validation error: %v", err)}
		}
		if err := validateS3ProviderAPIRequest(p, mycluster); err != nil {
			return s3ProviderCRUDHTTPResponse{statusCode: http.StatusBadRequest, message: fmt.Sprintf("Validation error: %v", err)}
		}
		if err := mycluster.AddS3Provider(p); err != nil {
			return s3ProviderCRUDHTTPResponse{statusCode: http.StatusConflict, message: fmt.Sprintf("Failed to add S3 provider: %v", err)}
		}
		if err := mycluster.SaveS3Providers(); err != nil {
			// Rollback the in-memory add so state does not diverge from disk.
			if rbErr := mycluster.RemoveS3Provider(p.Name); rbErr != nil {
				mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr,
					"Rollback of in-memory add failed for %q: %v", p.Name, rbErr)
			}
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr,
				"Failed to persist S3 providers after add of %q: %v", p.Name, err)
			return s3ProviderCRUDHTTPResponse{statusCode: http.StatusInternalServerError, message: fmt.Sprintf("Failed to persist S3 provider: %v", err)}
		}
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
			"S3 provider %q added to cluster library", p.Name)
		return s3ProviderCRUDHTTPResponse{statusCode: http.StatusCreated}
	})
	writeS3ProviderCRUDResponse(w, resp)
}

// prepareModifyProvider builds a fully-validated S3Provider for the modify path.
// It looks up the existing provider so it can (a) preserve blank credentials
// ("no change" convention from the UI edit form) and (b) return the old state
// for rollback on save failure. Validation runs after the credential merge so
// that a blank AccessKey/SecretKey does not trigger "required" errors.
// Returns the merged+validated provider, the pre-modification snapshot (may be
// nil when the provider is not found), and any validation error.
func prepareModifyProvider(req s3ProviderRequest, mycluster *cluster.Cluster) (config.S3Provider, *config.S3Provider, error) {
	p := config.S3Provider{
		Name:           req.Name,
		ProviderSource: req.ProviderSource,
		ProviderApp:    req.ProviderApp,
		Endpoint:       req.Endpoint,
		Region:         req.Region,
		AccessKey:      req.AccessKey,
		SecretKey:      req.SecretKey,
		Cloud18SSO:     req.Cloud18SSO,
		RoleArn:        req.RoleArn,
		Bucket:         req.Bucket,
	}

	// Capture old state and merge blank credentials before validation.
	var oldProvider *config.S3Provider
	for _, sp := range mycluster.GetS3ProvidersSnapshot() {
		if sp.Name == p.Name {
			cp := sp
			oldProvider = &cp
			break
		}
	}
	// a provider reached with the Cloud18 SSO keeps no keys (#2091)
	if oldProvider != nil && p.ProviderSource == oldProvider.ProviderSource && !p.Cloud18SSO {
		if p.AccessKey == "" {
			p.AccessKey = oldProvider.AccessKey
		}
		if p.SecretKey == "" {
			p.SecretKey = oldProvider.SecretKey
		}
	}
	// the bucket a provider was delivered with stays when the edit form does not send it
	if oldProvider != nil && p.Bucket == "" {
		p.Bucket = oldProvider.Bucket
	}

	if err := p.Validate(); err != nil {
		return config.S3Provider{}, oldProvider, err
	}
	if err := validateS3ProviderAPIRequest(p, mycluster); err != nil {
		return config.S3Provider{}, oldProvider, err
	}
	return p, oldProvider, nil
}

// handlerMuxClusterS3ProviderModify validates and updates an existing S3 provider.
// The provider name is taken from the URL path; any name in the request body is ignored.
func (repman *ReplicationManager) handlerMuxClusterS3ProviderModify(w http.ResponseWriter, r *http.Request) {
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
	logLegacyS3ProviderMethodUsage(mycluster, "/api/clusters/{clusterName}/s3providers/{name}/modify", r.Method, http.MethodPut)
	if mycluster.S3ProvidersPinned() {
		http.Error(w, "The S3 providers are set by a config file (s3-provider): change them there", http.StatusConflict)
		return
	}
	resp := executeS3ProviderCRUDTransaction(mycluster, func() s3ProviderCRUDHTTPResponse {
		var req s3ProviderRequest
		legacyUnknownFieldAccepted, err := decodeS3ProviderRequestBody(w, r, &req)
		if err != nil {
			return s3ProviderCRUDHTTPResponse{statusCode: http.StatusBadRequest, message: err.Error()}
		}
		if legacyUnknownFieldAccepted {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
				"Deprecated S3 provider modify payload with unknown fields accepted for compatibility")
		}
		// URL path name is authoritative to prevent accidental rename.
		req.Name = vars["name"]
		p, oldProvider, err := prepareModifyProvider(req, mycluster)
		if err != nil {
			return s3ProviderCRUDHTTPResponse{statusCode: http.StatusBadRequest, message: fmt.Sprintf("Validation error: %v", err)}
		}
		if err := mycluster.UpdateS3Provider(p); err != nil {
			return s3ProviderCRUDHTTPResponse{statusCode: http.StatusNotFound, message: fmt.Sprintf("Failed to update S3 provider: %v", err)}
		}
		if err := mycluster.SaveS3Providers(); err != nil {
			// Rollback the in-memory update so state does not diverge from disk.
			if oldProvider != nil {
				if rbErr := mycluster.UpdateS3Provider(*oldProvider); rbErr != nil {
					mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr,
						"Rollback of in-memory modify failed for %q: %v", p.Name, rbErr)
				}
			}
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr,
				"Failed to persist S3 providers after modify of %q: %v", p.Name, err)
			return s3ProviderCRUDHTTPResponse{statusCode: http.StatusInternalServerError, message: fmt.Sprintf("Failed to persist S3 provider: %v", err)}
		}
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
			"S3 provider %q modified in cluster library", p.Name)
		return s3ProviderCRUDHTTPResponse{statusCode: http.StatusOK}
	})
	writeS3ProviderCRUDResponse(w, resp)
}

// handlerMuxClusterS3ProviderDrop removes an S3 provider from the cluster library.
func (repman *ReplicationManager) handlerMuxClusterS3ProviderDrop(w http.ResponseWriter, r *http.Request) {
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
	logLegacyS3ProviderMethodUsage(mycluster, "/api/clusters/{clusterName}/s3providers/{name}/drop", r.Method, http.MethodDelete)
	if mycluster.S3ProvidersPinned() {
		http.Error(w, "The S3 providers are set by a config file (s3-provider): change them there", http.StatusConflict)
		return
	}
	resp := executeS3ProviderCRUDTransaction(mycluster, func() s3ProviderCRUDHTTPResponse {
		name := vars["name"]
		// Capture old state before removal so we can roll back if save fails.
		var oldProvider *config.S3Provider
		for _, sp := range mycluster.GetS3ProvidersSnapshot() {
			if sp.Name == name {
				cp := sp
				oldProvider = &cp
				break
			}
		}
		if err := mycluster.RemoveS3Provider(name); err != nil {
			return s3ProviderCRUDHTTPResponse{statusCode: http.StatusNotFound, message: fmt.Sprintf("Failed to remove S3 provider: %v", err)}
		}
		if err := mycluster.SaveS3Providers(); err != nil {
			// Rollback the in-memory removal so state does not diverge from disk.
			if oldProvider != nil {
				if rbErr := mycluster.AddS3Provider(*oldProvider); rbErr != nil {
					mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr,
						"Rollback of in-memory drop failed for %q: %v", name, rbErr)
				}
			}
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr,
				"Failed to persist S3 providers after drop of %q: %v", name, err)
			return s3ProviderCRUDHTTPResponse{statusCode: http.StatusInternalServerError, message: fmt.Sprintf("Failed to persist S3 provider: %v", err)}
		}
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
			"S3 provider %q dropped from cluster library", name)
		return s3ProviderCRUDHTTPResponse{statusCode: http.StatusOK}
	})
	writeS3ProviderCRUDResponse(w, resp)
}

// s3ProviderReference represents a single mount reference to a provider.
type s3ProviderReference struct {
	AppID        string `json:"appId"`
	AppName      string `json:"appName"`
	MountName    string `json:"mountName"`
	ProviderName string `json:"providerName"`
	Status       string `json:"status"`
	Fields       struct {
		Endpoint string `json:"endpoint,omitempty"`
		Region   string `json:"region,omitempty"`
		Bucket   string `json:"bucket,omitempty"`
	} `json:"fields"`
}

// s3ProviderReferencesResponse is the API response for provider reference discovery.
type s3ProviderReferencesResponse struct {
	ProviderName   string                `json:"providerName"`
	ProviderFound  bool                  `json:"providerFound"`
	ReferenceCount int                   `json:"referenceCount"`
	References     []s3ProviderReference `json:"references"`
}

// buildS3ProviderReferencesResponse scans mycluster.Apps for S3 mounts that
// reference providerName and returns the populated response. provider may be nil
// when the named provider no longer exists in the library (stale references are
// still returned with status "provider_missing"). Extracted for testability.
func buildS3ProviderReferencesResponse(mycluster *cluster.Cluster, providerName string, provider *config.S3Provider) s3ProviderReferencesResponse {
	references := []s3ProviderReference{}
	providerEndpoint := ""
	providerRegion := ""
	providerSourceKnown := false
	if provider != nil {
		effectiveEndpoint, effectiveRegion, _, _ := mycluster.ResolveS3ProviderEffectiveValues(*provider)
		switch provider.ProviderSource {
		case config.S3ProviderSourceApp, config.S3ProviderSourceCustom:
			providerSourceKnown = true
			providerEndpoint = effectiveEndpoint
			providerRegion = effectiveRegion
		}
	}

	for _, snap := range mycluster.S3MountReferencesSnapshot(providerName) {
		ref := s3ProviderReference{
			AppID:        snap.AppID,
			AppName:      snap.AppName,
			MountName:    snap.MountName,
			ProviderName: snap.ProviderName,
			Status:       "unknown",
		}
		ref.Fields.Endpoint = snap.Endpoint
		ref.Fields.Region = snap.Region
		ref.Fields.Bucket = snap.Bucket

		if provider == nil {
			ref.Status = "provider_missing"
		} else if !providerSourceKnown {
			ref.Status = "unknown"
		} else if snap.Endpoint == providerEndpoint && snap.Region == providerRegion {
			ref.Status = "matches_provider"
		} else {
			ref.Status = "customized"
		}

		references = append(references, ref)
	}
	return s3ProviderReferencesResponse{
		ProviderName:   providerName,
		ProviderFound:  provider != nil,
		ReferenceCount: len(references),
		References:     references,
	}
}

// handlerMuxClusterS3ProviderReferences returns all app S3 mounts that reference a given provider.
func (repman *ReplicationManager) handlerMuxClusterS3ProviderReferences(w http.ResponseWriter, r *http.Request) {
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

	providerName := strings.TrimSpace(vars["name"])
	if providerName == "" {
		http.Error(w, "Provider name is required", http.StatusBadRequest)
		return
	}
	if len(providerName) > 255 {
		http.Error(w, "Provider name too long", http.StatusBadRequest)
		return
	}

	providers := mycluster.GetS3ProvidersSnapshot()

	// Find the provider; providerFound distinguishes "not found" from "zero references".
	var provider *config.S3Provider
	for i := range providers {
		if providers[i].Name == providerName {
			p := providers[i]
			provider = &p
			break
		}
	}

	resp := buildS3ProviderReferencesResponse(mycluster, providerName, provider)

	w.Header().Set("Content-Type", "application/json")
	e := json.NewEncoder(w)
	e.SetIndent("", "\t")
	if err := e.Encode(resp); err != nil {
		http.Error(w, "Encoding error", http.StatusInternalServerError)
		return
	}
}

// s3SyncRequest is the shared JSON request body for the sync preview and apply endpoints.
type s3SyncRequest struct {
	Targets       []cluster.SyncTarget `json:"targets"`
	RevisionToken string               `json:"revisionToken,omitempty"`
}

const s3SyncRequestBodyMaxBytes int64 = 1 << 20 // 1 MiB

func decodeS3SyncRequestBody(w http.ResponseWriter, r *http.Request, req *s3SyncRequest) (int, error) {
	r.Body = http.MaxBytesReader(w, r.Body, s3SyncRequestBodyMaxBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(req); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return http.StatusRequestEntityTooLarge, fmt.Errorf("request body too large (max %d bytes)", s3SyncRequestBodyMaxBytes)
		}
		return http.StatusBadRequest, fmt.Errorf("Invalid request body: %w", err)
	}
	// Reject trailing garbage after the first JSON value.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return http.StatusBadRequest, fmt.Errorf("Invalid request body: unexpected trailing content")
	}
	return http.StatusOK, nil
}

func validateS3SyncApplyRevisionToken(revisionToken string) error {
	token := strings.TrimSpace(revisionToken)
	if token == "" {
		return fmt.Errorf("revisionToken is required; run preview again before apply")
	}
	if !cluster.IsValidS3SyncRevisionToken(token) {
		return fmt.Errorf("revisionToken is malformed; run preview again before apply")
	}
	return nil
}

// parseS3SyncRequest validates the cluster, ACL, provider name, and decodes the
// request body. It returns the cluster, provider name, and decoded targets, or
// writes an HTTP error and returns false.
func parseS3SyncRequest(repman *ReplicationManager, w http.ResponseWriter, r *http.Request) (*cluster.Cluster, string, s3SyncRequest, bool) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return nil, "", s3SyncRequest{}, false
	}
	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return nil, "", s3SyncRequest{}, false
	}

	providerName := vars["name"]
	if err := config.ValidateS3ProviderName(providerName); err != nil {
		http.Error(w, "Invalid provider name: "+err.Error(), http.StatusBadRequest)
		return nil, "", s3SyncRequest{}, false
	}

	var req s3SyncRequest
	if statusCode, err := decodeS3SyncRequestBody(w, r, &req); err != nil {
		http.Error(w, err.Error(), statusCode)
		return nil, "", s3SyncRequest{}, false
	}
	if len(req.Targets) == 0 {
		http.Error(w, "targets must not be empty", http.StatusBadRequest)
		return nil, "", s3SyncRequest{}, false
	}
	if len(req.Targets) > cluster.SyncMaxTargets {
		http.Error(w, fmt.Sprintf("too many targets: max %d", cluster.SyncMaxTargets), http.StatusBadRequest)
		return nil, "", s3SyncRequest{}, false
	}
	for i, t := range req.Targets {
		if strings.TrimSpace(t.AppId) == "" || strings.TrimSpace(t.MountName) == "" {
			http.Error(w, fmt.Sprintf("invalid target at index %d: appId and mountName are required", i), http.StatusBadRequest)
			return nil, "", s3SyncRequest{}, false
		}
	}
	return mycluster, providerName, req, true
}

// handlerMuxClusterS3ProviderSyncPreview performs a dry-run preview of syncing
// one or more mounts from a named provider. No state is mutated.
//
// POST /api/clusters/{clusterName}/s3providers/{name}/sync/preview
func (repman *ReplicationManager) handlerMuxClusterS3ProviderSyncPreview(w http.ResponseWriter, r *http.Request) {
	mycluster, providerName, req, ok := parseS3SyncRequest(repman, w, r)
	if !ok {
		return
	}

	resp := mycluster.PreviewS3ProviderSync(providerName, req.Targets)

	w.Header().Set("Content-Type", "application/json")
	e := json.NewEncoder(w)
	e.SetIndent("", "\t")
	if err := e.Encode(resp); err != nil {
		http.Error(w, "Encoding error", http.StatusInternalServerError)
	}
}

// handlerMuxClusterS3ProviderSyncApply applies provider-managed field values to
// one or more mounts. Only endpoint, region, accessKey, and secretKey are
// overwritten; all mount-specific fields are preserved.
//
// POST /api/clusters/{clusterName}/s3providers/{name}/sync/apply
func (repman *ReplicationManager) handlerMuxClusterS3ProviderSyncApply(w http.ResponseWriter, r *http.Request) {
	mycluster, providerName, req, ok := parseS3SyncRequest(repman, w, r)
	if !ok {
		return
	}
	if err := validateS3SyncApplyRevisionToken(req.RevisionToken); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	resp := mycluster.ApplyS3ProviderSync(providerName, req.Targets, req.RevisionToken)

	w.Header().Set("Content-Type", "application/json")
	e := json.NewEncoder(w)
	e.SetIndent("", "\t")
	if err := e.Encode(resp); err != nil {
		http.Error(w, "Encoding error", http.StatusInternalServerError)
	}
}

func (repman *ReplicationManager) handlerMuxInterventionStart(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		var body struct {
			Reason  string `json:"reason"`
			StartAt string `json:"startAt"`
			EndAt   string `json:"endAt"`
		}
		if r.Body != nil {
			json.NewDecoder(r.Body).Decode(&body)
		}
		if body.Reason == "" {
			body.Reason = "No reason provided"
		}

		startAt := time.Now()
		if body.StartAt != "" {
			if t, err := time.Parse(time.RFC3339, body.StartAt); err == nil {
				startAt = t
			}
		}
		var autoEndAt time.Time
		if body.EndAt != "" {
			if t, err := time.Parse(time.RFC3339, body.EndAt); err == nil {
				autoEndAt = t
			}
		}

		user := repman.GetUserFromRequest(r)
		if err := mycluster.StartInterventionAt(user, body.Reason, "cluster", startAt, autoEndAt); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.Write([]byte("Intervention started"))
	} else {
		http.Error(w, "Cluster Not Found", http.StatusInternalServerError)
	}
}

func (repman *ReplicationManager) handlerMuxInterventionEnd(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		user := repman.GetUserFromRequest(r)
		if err := mycluster.EndIntervention(user); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.Write([]byte("Intervention ended"))
	} else {
		http.Error(w, "Cluster Not Found", http.StatusInternalServerError)
	}
}

// @Summary Toggle server active/standby (calm-period switchover)
// @Description Flips this replication-manager between Active and Standby and propagates the new status to all its clusters (yield to peer / take over). Calm-period only: refused with 409 during split brain, when the arbitration is in control.
// @Tags ClusterActions
// @Produce plain
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Server set to Active|Standby"
// @Failure 403 {string} string "No valid ACL"
// @Failure 409 {string} string "cannot toggle active status during split brain"
// @Failure 500 {string} string "Cluster Not Found"
// @Router /api/clusters/{clusterName}/actions/set-active-status [get]
// proxyLostEventsFromPeer relays a lost-events request to the arbitration
// peer (authenticated server-side with the cluster-test credentials, like the
// split-brain simulator's peer calls). Returns true when the peer answered
// with the record; false lets the caller fall back to its own 404.
func (repman *ReplicationManager) proxyLostEventsFromPeer(w http.ResponseWriter, r *http.Request, clusterName string, serverName string) bool {
	base, token, err := repman.peerSplitBrainLogin(clusterName)
	if err != nil {
		return false
	}
	q := r.URL.Query()
	q.Set("local", "1")
	url := base + "/api/clusters/" + clusterName + "/servers/" + serverName + "/lost-events?" + q.Encode()
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Repman-Lost-Events-Source", "peer")
	io.Copy(w, resp.Body)
	return true
}

// handlerMuxServerLostEvents serves the LOST-EVENTS VIEWER: the decoded
// statements of the server's last divergence (what happened) and, when the
// delta is flashback-able, the exact undo (--flashback rendering).
// Paginated by BINARY POSITION in the decoded file — a divergence on a busy
// master decodes to gigabytes, so the server seeks in O(1) to ?pos= and
// returns one bounded, line-aligned chunk (?bytes=, default 256KB, max 4MB).
// ?file=flashback selects the undo rendering (default: forward).
// The first page (pos=0 or omitted) is where a client reads the crash
// analysis verdict (deltaFlashable, counts) shipped in every response.
// @Summary Lost events of the last divergence, paginated statement listing
// handlerMuxClusterRejoin — CLUSTER action: explicitly (re-)arm the rejoin of the
// diverged old master with an operator-chosen method (GUI delta viewer). The cluster
// owns the crash history and the elected master; RearmRejoin copies the history crash
// back to the working set with the method, and the next monitor tick runs it (one-shot).
// Two verbs: /actions/rejoin for safe methods (cluster-failover), /actions/unsafe-rejoin
// for destructive ones (cluster-failover + cluster-rejoin-unsafe). The method must match
// its verb. Target is the latest divergence, or ?server= to pick a specific one.
// @Summary Rejoin the diverged master with a chosen recovery method
// @Description Explicitly (re-)arms the rejoin using the operator-chosen method. Safe methods use /actions/rejoin (needs cluster-failover); destructive methods (ignore-delta-force, bootstrap-repli-ftwrl, reset-master-reslave) use /actions/unsafe-rejoin (needs cluster-failover + cluster-rejoin-unsafe). The method must match its verb.
// @Tags ClusterActions
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param method path string true "Rejoin method. Safe (via /actions/rejoin): flashback, logical-dump (direct master dump), logical-backup, physical-backup, rejoin-script. Destructive (via /actions/unsafe-rejoin): ignore-delta-force, bootstrap-repli-ftwrl, reset-master-reslave" Enums(flashback, logical-dump, logical-backup, physical-backup, rejoin-script, ignore-delta-force, bootstrap-repli-ftwrl, reset-master-reslave)
// @Success 200 {string} string "Rejoin armed"
// @Failure 400 {string} string "Invalid rejoin method / wrong verb"
// @Failure 403 {string} string "No valid ACL / method needs the unsafe verb"
// @Failure 404 {string} string "No crash history to rejoin"
// @Failure 500 {string} string "No cluster"
// @Router /api/clusters/{clusterName}/actions/rejoin/{method} [post]
// @Router /api/clusters/{clusterName}/actions/unsafe-rejoin/{method} [post]
func (repman *ReplicationManager) handlerMuxClusterRejoin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "No cluster", http.StatusInternalServerError)
		return
	}
	// ACL: the URL verb carries the grant tier — /actions/rejoin needs
	// cluster-failover; /actions/unsafe-rejoin needs cluster-failover +
	// cluster-rejoin-unsafe (databaseACLRules). IsValidClusterACL enforces it.
	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}
	method := vars["method"]
	if !cluster.IsValidRejoinMethod(method) || method == "" {
		http.Error(w, "Invalid rejoin method", http.StatusBadRequest)
		return
	}
	// The method must match its verb: a destructive method can only be requested via
	// /actions/unsafe-rejoin (so a caller with only cluster-failover cannot dodge the
	// cluster-rejoin-unsafe grant by posting it to /actions/rejoin), and the unsafe
	// verb is reserved for destructive methods.
	unsafeRoute := strings.Contains(r.URL.Path, "/actions/unsafe-rejoin/")
	if cluster.IsUnsafeRejoinMethod(method) != unsafeRoute {
		if unsafeRoute {
			http.Error(w, "unsafe-rejoin is only for destructive methods; use /actions/rejoin/"+method, http.StatusBadRequest)
		} else {
			http.Error(w, "rejoin method "+method+" is destructive; use /actions/unsafe-rejoin/"+method, http.StatusForbidden)
		}
		return
	}
	// CLUSTER-level action: the backend owns the crash history and knows the diverged
	// old master, so it resolves the target itself — the client never names a server.
	target := mycluster.LatestCrashURL()
	if target == "" || !mycluster.RearmRejoin(target, method) {
		http.Error(w, "No crash history to rejoin", http.StatusNotFound)
		return
	}
	// Run it NOW instead of only arming it and waiting for ProcessArmedRejoins to
	// pick it up on a later tick. The operator already chose the target and method,
	// so there is nothing to defer — and the deferred pickup was racing the crash
	// purge (cluster.Crashes gets cleared once the DBs look up), which silently
	// dropped the armed rejoin so it never ran. Execute directly (same call
	// ProcessArmedRejoins makes), guarded on IsActive as it is there; the arm remains
	// as a backstop. Goroutine so the HTTP response returns promptly — the rejoin can
	// be a multi-minute mysqldump reseed.
	status := "armed"
	if mycluster.IsActive() {
		if srv := mycluster.GetServerFromURL(target); srv != nil {
			go srv.ReplicationLink().Rejoin()
			status = "running"
		}
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"rejoin":"%s","cluster":"%s","server":"%s","method":"%s"}`, status, mycluster.Name, target, method)
}

// @Failure 403 {string} string "No valid ACL"
// @Router /api/clusters/{clusterName}/servers/{serverName}/lost-events [get]
func (repman *ReplicationManager) handlerMuxServerLostEvents(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "No cluster", 500)
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}
	node := mycluster.GetServerFromName(vars["serverName"])
	if node == nil {
		// The crashes viewer addresses servers by URL (host:port) as well as id.
		node = mycluster.GetServerFromURL(vars["serverName"])
	}
	if node == nil {
		http.Error(w, "Server Not Found", 500)
		return
	}
	var crash *cluster.Crash
	if tsStr := r.URL.Query().Get("ts"); tsStr != "" {
		// Explorer addressing a specific historical divergence by its
		// failover timestamp (from failoverHistory).
		ts, _ := strconv.ParseInt(tsStr, 10, 64)
		crash = mycluster.GetCrashForServerAt(node.URL, ts)
	} else {
		crash = mycluster.GetLatestCrashForServer(node.URL)
	}
	if crash == nil {
		// Crash records are LOCAL to the instance that performed the failover.
		// The divergence is real wherever the operator looks from (the server
		// sits in SlaveErr on both peers), so pull the record through from the
		// arbitration peer instead of answering "nothing here". local=1 stops
		// two record-less peers from ping-ponging.
		if r.URL.Query().Get("local") == "" && mycluster.Conf.ArbitrationPeerHosts != "" {
			if repman.proxyLostEventsFromPeer(w, r, vars["clusterName"], vars["serverName"]) {
				return
			}
		}
		http.Error(w, "No crash record for this server on either replication-manager", 404)
		return
	}
	path := crash.DeltaDecoded
	if r.URL.Query().Get("file") == "flashback" {
		path = crash.DeltaFlashbackDecoded
	}
	pos, _ := strconv.ParseInt(r.URL.Query().Get("pos"), 10, 64)
	maxBytes, _ := strconv.ParseInt(r.URL.Query().Get("bytes"), 10, 64)
	var page *cluster.LostEventsPage
	if path != "" {
		var err error
		page, err = cluster.ReadLostEventsPage(path, pos, maxBytes)
		if err != nil {
			http.Error(w, "Could not read decoded lost events: "+err.Error(), 500)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	e := json.NewEncoder(w)
	e.SetIndent("", "\t")
	if err := e.Encode(struct {
		Crash         *cluster.Crash               `json:"crash"`
		File          string                       `json:"file"`
		Page          *cluster.LostEventsPage      `json:"page"`
		RejoinMethods []cluster.RejoinMethodStatus `json:"rejoinMethods"`
	}{crash, path, page, mycluster.RejoinMethodsStatus()}); err != nil {
		http.Error(w, "Encoding error", 500)
	}
}

func (repman *ReplicationManager) handlerMuxSetActiveStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		if err := repman.toggleServerActiveStatus(); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.Write([]byte("Server set to " + repman.Status))
	} else {
		http.Error(w, "Cluster Not Found", http.StatusInternalServerError)
	}
}

// @Summary Toggle server active/standby (server-level, calm-period switchover)
// @Description Flips this replication-manager between Active and Standby and propagates the new status to all its clusters (yield to peer / take over). Calm-period only: refused with 409 during split brain. Server-level counterpart of the per-cluster set-active-status endpoint.
// @Tags Monitor
// @Produce plain
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Success 200 {string} string "Server set to Active|Standby"
// @Failure 403 {string} string "No valid ACL"
// @Failure 409 {string} string "cannot toggle active status during split brain"
// @Router /api/actions/set-active-status [get]
func (repman *ReplicationManager) handlerMuxSetServerActiveStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if valid, _ := repman.IsValidClusterACL(r, repman.currentCluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}
	if err := repman.toggleServerActiveStatus(); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	w.Write([]byte("Server set to " + repman.Status))
}

// handlerMuxFetchDynamicClustersFromGit imports dynamic clusters that exist
// in the main config git repo (repman.Conf.GitUrl) but are missing from this
// instance's live working directory. Manual, admin-only, missing-only, no
// overwrite.
//
// @Summary Import missing dynamic clusters from the main config git repo
// @Description Clones the main config git repo and starts any dynamic cluster found there that is not already known locally. Existing clusters are never overwritten. Always returns 200 with a partial-success result unless the whole action cannot start.
// @Tags Cluster
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Success 200 {object} DynamicClusterImportResult "Import result, possibly with per-cluster errors"
// @Failure 403 {string} string "administrator access required, or instance not eligible (requires a registered Cloud18 account on a paid plan)"
// @Failure 405 {string} string "method not allowed"
// @Failure 500 {string} string "action could not start"
// @Router /api/clusters/actions/fetch-dynamic-from-git [post]
func (repman *ReplicationManager) handlerMuxFetchDynamicClustersFromGit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}

	claims, err := repman.GetJWTClaims(r)
	if err != nil || !repman.isInstanceAdminSession(claims) {
		http.Error(w, `{"error":"administrator access required"}`, http.StatusForbidden)
		return
	}

	if !repman.Conf.IsEnterprisePlan() {
		http.Error(w, `{"error":"dynamic cluster git import requires a registered Cloud18 account with a support, support-services, or partner subscription plan"}`, http.StatusForbidden)
		return
	}

	result, err := repman.FetchDynamicClustersFromGit()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(result)
}

func (repman *ReplicationManager) toggleServerActiveStatus() error {
	// Calm-period only: during a split brain the arbitration decides who is
	// active. A manual toggle would fight it and can leave the pair dual-active,
	// so refuse it while split brain is set — let the arbitration converge first.
	if repman.SplitBrain {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlWarn, "Refusing manual active/standby toggle during split brain — arbitration is in control")
		return errors.New("cannot toggle active status during split brain (arbitration is in control)")
	}
	var newStatus string
	if repman.Status == cluster.ConstMonitorActif {
		newStatus = cluster.ConstMonitorStandby
	} else {
		newStatus = cluster.ConstMonitorActif
	}
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlInfo, "Server status toggled via API: %s -> %s", repman.Status, newStatus)
	repman.Status = newStatus
	for _, cl := range repman.Clusters {
		cl.SetActiveStatus(newStatus)
		if repman.Conf.Arbitration {
			if err := cl.ForceArbitratorElection(); err != nil {
				cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlWarn, "Arbitrator election after server toggle failed: %s", err)
			}
		}
	}
	return nil
}

// handlerMuxClusterPrice answers one cluster's rows of the running month statement.
// @Summary Price of a cluster for the running month
// @Description The cluster's month statement: partner, sponsors and, per unit family (DBU, failover DBU, APU, BKU, BAU), plan, over-commit and under-commit in unit-months, unit price, EUR accrued, rate and projection. Integrated per monitoring period by the resource manager.
// @Tags Cluster
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {object} cluster.ClusterStatement
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "No statement yet"
// @Router /api/clusters/{clusterName}/price [get]
func (repman *ReplicationManager) handlerMuxClusterPrice(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "No cluster", http.StatusNotFound)
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}
	if repman.resourceManager == nil {
		http.Error(w, "ResourceManager not ready", http.StatusServiceUnavailable)
		return
	}
	cs, ok := repman.resourceManager.ClusterStatementOf(mycluster.Name, time.Now())
	if !ok {
		http.Error(w, "No statement yet for "+mycluster.Name+": the first monitoring tick has not pushed its usage", http.StatusNotFound)
		return
	}
	st, _ := repman.resourceManager.Statement("", time.Now())
	out := map[string]any{"month": st.Month, "elapsedPct": st.ElapsedPct, "currency": st.Currency, "prices": st.Prices, "cluster": cs}
	repman.jsonResponse(out, w)
}

// seededServerHost is the db-servers-hosts entry of a database added by type: a PostgreSQL
// server is declared host:port/postgres, as the PostgreSQL app declares itself
// (registerEngineAppAsServer). Without the suffix, a topology other than pg-stream or
// pg-logical monitors it as MySQL (#2196).
func seededServerHost(srvtype, host, port string) string {
	if srvtype == "postgresql" {
		return host + ":" + port + "/postgres"
	}
	return host + ":" + port
}

// isExternalOpsSetting: the cluster settings that name the external SysOps / DBOps (#2371).
func isExternalOpsSetting(name string) bool {
	return name == "cloud18-external-sysops" || name == "cloud18-external-dbops"
}

// setExternalOps sets or clears a cluster's external SysOps / DBOps and its status (#2371); the
// caller (setClusterSetting) saves the configuration.
func setExternalOps(mycluster *cluster.Cluster, name string, value string) error {
	v := strings.TrimSpace(value)
	if v != "" {
		if a, err := mail.ParseAddress(v); err != nil || a.Address != v {
			return fmt.Errorf("%s must be an email address or empty, got %q", name, value)
		}
	}
	status := ""
	if v != "" {
		status = config.ExternalActive
	}
	if name == "cloud18-external-sysops" {
		mycluster.SetCloud18ExternalSysOps(v)
		mycluster.Conf.Cloud18ExternalSysOpsStatus = status
	} else {
		mycluster.SetCloud18ExternalDbOps(v)
		mycluster.Conf.Cloud18ExternalDbOpsStatus = status
	}
	return nil
}
