// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Author: Stephane Varoqui  <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/codegangsta/negroni"
	"github.com/gorilla/mux"
	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/signal18/replication-manager/utils/jobapi"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func (repman *ReplicationManager) apiDatabaseUnprotectedHandler(router *mux.Router) {
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/secret-login", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.secretLoginHandler)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/secret-login", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.secretLoginHandler)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/is-master", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServersIsMasterStatus)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/is-master", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServersPortIsMasterStatus)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/is-slave", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServersIsSlaveStatus)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/is-slave", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServersPortIsSlaveStatus)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/is-failed", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerIsFailedStatus)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/is-failed", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerIsFailedStatus)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/is-slave-error", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerIsSlaveErrorStatus)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/is-slave-error", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerIsSlaveErrorStatus)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/is-slave-stopped", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerIsSlaveStopStatus)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/is-slave-stopped", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerIsSlaveStopStatus)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/is-slave-late", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerIsSlaveLateStatus)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/is-slave-late", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerIsSlaveLateStatus)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/is-standalone", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerIsStandAloneStatus)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/is-standalone", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerIsStandAloneStatus)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/is-in-task/{taskname}", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerIsInTask)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/is-in-errstate/{errstate}", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerIsInErrorState)),
	))
	// needs/{taskname} moved to apiDatabaseProtectedHandler (requires db-jobs grant)
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/need-restart", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerNeedRestart)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/need-reprov", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerNeedReprov)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/need-prov", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerNeedProv)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/need-unprov", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerNeedUnprov)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/need-start", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerNeedStart)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/need-stop", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerNeedStop)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/need-config-fetch", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerNeedConfigFetch)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/need-config-refresh", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerNeedConfigRefresh)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/need-config-refresh", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerNeedConfigRefresh)),
	))
	router.Handle("/api/clusters/{clusterName}/need-rolling-reprov", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerNeedRollingReprov)),
	))

	router.Handle("/api/clusters/{clusterName}/need-rolling-restart", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerNeedRollingRestart)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/config", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerConfig)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/config/{dummy}", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerConfig)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/config-receiver", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServersPortConfigReceiver)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/config-dummy-sender", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerConfigDummySender)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/config-path-preserve/{preserve}", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServersConfigPathPreserve)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/config", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServersPortConfig)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/config/{dummy}", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServersPortConfig)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/config-gen", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServersPortRegenerateConfig)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/config-receiver", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServersPortConfigReceiver)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/config-dummy-sender", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServersPortConfigDummySender)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/config-path-preserve/{preserve}", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServersPortConfigPathPreserve)),
	))
	// write-log, receive-task, job-state moved to apiDatabaseProtectedHandler (requires db-jobs grant)
}

func (repman *ReplicationManager) apiDatabaseProtectedHandler(router *mux.Router) {
	//PROTECTED ENDPOINTS FOR SERVERS
	// the host (VM) of a server: api_database_host.go
	repman.apiDatabaseHostHandlers(router)
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServer)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/attr/{attrName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerAttribute)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/backup", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServersPortBackup)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/jobs", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerGetJobEntries)),
	))
	// DBU consumed push: the thin system-level sensor running in the DB container
	// (authenticated via secret-login, same JWT as the other dbjob callbacks)
	// POSTs the four raw per-axis period maxima; repman computes the DBU here so
	// the client's DB CPU is never spent on it.
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/dbu", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerDBUConsumed)),
	))
	// APU consumed push: the thin compute sensor running in an app/proxy jobs
	// sidecar (same JWT as the dbjob callbacks) POSTs the raw per-axis period maxima
	// for one stateless Compute unit (kind = app|proxy); repman projects them to APU.
	router.Handle("/api/clusters/{clusterName}/apu/{kind}/{name}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxAppAPUConsumed)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/processlist", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerProcesslist)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/variables", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerVariables)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/variables-preserve", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerVariablePreserve)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/variables-accept", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerVariableAccept)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/variables-clear", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerVariableClear)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/config-files", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerConfigFiles)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/config-files-clear-delta", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerClearDelta)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/variables-set-custom", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerVariableSetCustom)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/status", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerStatus)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/status-delta", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerStatusDelta)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/auditlog", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerAuditLog)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/errorlog", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerErrorLog)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/sqlerrorlog", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerSqlErrorLog)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/slow-queries", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerSlowLog)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/digest-statements-pfs", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerPFSStatements)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/digest-statements-slow", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerPFSStatementsSlowLog)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/tables", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerTables)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/vtables", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerVTables)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/schemas", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerSchemas)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/status-innodb", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerInnoDBStatus)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/all-slaves-status", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerAllSlavesStatus)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/master-status", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerMasterStatus)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/service/{orchestrator}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxGetDatabaseServiceConfig)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/meta-data-locks", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerMetaDataLocks)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/query-response-time", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerQueryResponseTime)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/jobs-upgrade", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerAllowJobsUpgrade)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/start", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerStart)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/start/{cfgAction}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerStart)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/stop", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerStop)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/restart", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerRestart)),
	)).Methods("POST")
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/upgrade", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerUpgrade)),
	)).Methods("POST")
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/abort", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerAbort)),
	)).Methods("POST")
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/clear", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerClear)),
	)).Methods("POST")
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/maintenance", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerMaintenance)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/set-maintenance", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerSetMaintenance)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/del-maintenance", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerDelMaintenance)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/switchover", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerSwitchover)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/set-prefered", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerSetPrefered)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/set-unrated", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerSetUnrated)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/set-ignored", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerSetIgnored)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/unprovision", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerUnprovision)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/provision", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerProvision)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/update-opensvc-template", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerUpdateOpensvcTemplate)),
	)).Methods("POST")

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/backup-physical", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerBackupPhysical)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/backup-logical", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerBackupLogical)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/backup-error-log", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerBackupErrorLog)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/backup-slowquery-log", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerBackupSlowQueryLog)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/optimize", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerOptimize)),
	))

	// POST only: it queues a job on the server, a GET from a link or a prefetch must not
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/upgrade-system-tables", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerUpgradeSystemTables)),
	)).Methods("POST")

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/reseed/{backupMethod}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerReseed)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/reseed/backup/{backupID}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerReseedFromBackup)),
	)).Methods(http.MethodPost)
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/reseed-restic", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerReseedRestic)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/pitr", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerPITR)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/reseed-cancel", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerReseedCancel)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/job-cancel/{task}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerTaskCancel)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/toggle-innodb-monitor", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSetInnoDBMonitor)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/wait-innodb-purge", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerWaitInnoDBPurge)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/toggle-slow-query-capture", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSwitchSlowQueryCapture)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/toggle-slow-query-table", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSwitchSlowQueryTable)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/toggle-slow-query", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSwitchSlowQuery)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/toggle-pfs-slow-query", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSwitchPFSSlowQuery)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/set-long-query-time/{queryTime}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSetLongQueryTime)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/toggle-read-only", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerSwitchReadOnly)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/toggle-meta-data-locks", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerSwitchMetaDataLocks)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/toggle-query-response-time", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerSwitchQueryResponseTime)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/toggle-sql-error-log", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerSwitchSqlErrorLog)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/reset-master", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerResetMaster)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/reset-slave-all", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerResetSlaveAll)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/flush-logs", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerFlushLogs)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/reset-pfs-queries", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerResetPFSQueries)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/start-slave", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerStartSlave)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/stop-slave", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerStopSlave)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/skip-replication-event", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSkipReplicationEvent)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/actions/run-jobs", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxRunJobs)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/queries/{queryDigest}/actions/kill-thread", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxQueryKillThread)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/queries/{queryDigest}/actions/kill-query", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxQueryKillQuery)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/queries/{queryDigest}/actions/explain-pfs", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxQueryExplainPFS)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/queries/{queryDigest}/actions/explain-slowlog", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxQueryExplainSlowLog)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/queries/{queryDigest}/actions/explain-pfs-cached", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxQueryExplainPFSCached)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/queries/explain-pfs-cached", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxQueryExplainPFSCachedAll)),
	))
	// PFS historical join-weight snapshots — time-machine endpoint.
	// GET .../pfs-join-weights          → list all available snapshots + weights
	// GET .../pfs-join-weights?from=YYYYMMDD_HH&to=YYYYMMDD_HH → bounded range
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/pfs-join-weights", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxPFSJoinWeightsHistory)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/queries/{queryDigest}/actions/analyze-pfs", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxQueryAnalyzePFS)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/queries/{queryDigest}/actions/analyze-slowlog", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxQueryAnalyzeSlowLog)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/actions/jobs-create-table", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerJobsCreateTable)),
	))
	// Job dispatch endpoints — needs/{taskname} is unprotected for backward
	// compatibility with old dbjobs scripts (pre-3.1.25) that use encrypted
	// body auth instead of JWT. The handler is read-only (returns true/false).
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/needs/{taskname}", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerNeeds)),
	))
	// Job endpoints use SecretLoginCheck (encrypted body auth) internally,
	// so validateTokenMiddleware is not needed and breaks backward compatibility
	// with old dbjobs scripts (pre-3.1.25) that don't use JWT.
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/write-log/{task}", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServersWriteLog)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/actions/receive-task/{taskname}", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerReceiveTask)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/actions/job-state/{taskname}/{jobstate}", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerJobState)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/actions/receive-jobs-check", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerJobsCheckReceiver)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/actions/send-jobs-upgrade", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerJobsUpgradeSender)),
	))
	router.Handle("/api/terminal/connect/clusters/{clusterName}/servers/{serverName}", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerTerminal)),
	))
	router.Handle("/api/terminal/connect/clusters/{clusterName}/servers/{serverName}/{command}", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerTerminal)),
	))
}

// handlerMuxServer handles the HTTP request to get the server details within a cluster.
// @Summary Get server details
// @Description Retrieves the details of a specified server within a cluster.
// @Tags Database
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {object} map[string]interface{} "Server details retrieved successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster" or "Server Not Found" or "Encoding error"
// @Router /api/clusters/{clusterName}/servers/{serverName} [get]
func (repman *ReplicationManager) handlerMuxServer(w http.ResponseWriter, r *http.Request) {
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

		var node *cluster.ServerMonitor
		if v, ok := vars["serverPort"]; ok && v != "" {
			node = mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		} else {
			node = mycluster.GetServerFromName(vars["serverName"])
		}
		if node == nil {
			http.Error(w, "Server Not Found", 500)
			return
		}

		var cont map[string]interface{}
		data, _ := json.Marshal(node)
		data, err = sjson.SetBytes(data, "binaryLogFiles", node.BinaryLogFiles.ToNewMap())
		if err != nil {
			http.Error(w, "Encoding error: "+err.Error(), 500)
			return
		}
		err = json.Unmarshal(data, &cont)
		if err != nil {
			http.Error(w, "Encoding error: "+err.Error(), 500)
			return
		}

		e := json.NewEncoder(w)
		e.SetIndent("", "\t")
		err = e.Encode(cont)
		if err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "API Error encoding JSON: %v", err)
			http.Error(w, "Encoding error", 500)
			return
		}
	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServer handles the HTTP request to get the server details within a cluster.
// @Summary Get server details
// @Description Retrieves the details of a specified server within a cluster.
// @Tags Database
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param attrName path string true "Attribute Name (using json path notation split by dot)"
// @Success 200 {object} map[string]interface{} "Server Attribute (partial based on attrName)"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster" or "Server Not Found" or "Attribute not found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/attr/{attrName} [get]
func (repman *ReplicationManager) handlerMuxServerAttribute(w http.ResponseWriter, r *http.Request) {
	//marshal unmarchal for ofuscation deep copy of struc
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)

	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		var node *cluster.ServerMonitor
		if v, ok := vars["serverPort"]; ok && v != "" {
			node = mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		} else {
			node = mycluster.GetServerFromName(vars["serverName"])
		}
		if node == nil {
			http.Error(w, "Server Not Found", 500)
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
		if jsonpath == "binaryLogFiles" {
			value, _ = json.Marshal(node.BinaryLogFiles.ToNewMap())
		} else {
			if strings.HasPrefix(jsonpath, "binaryLogFiles.") {
				data, _ := json.Marshal(node.BinaryLogFiles.ToNewMap())
				resultval = gjson.GetBytes(data, strings.TrimPrefix(jsonpath, "binaryLogFiles."))
			} else {
				data, _ := json.Marshal(node)
				resultval = gjson.GetBytes(data, jsonpath)
			}

			// if the value is not found, return an error
			if !resultval.Exists() {
				http.Error(w, "Attribute not found", 500)
				return
			}

			// convert the result to bytes
			value = []byte(resultval.String())
		}

		// Write the value to the response
		w.WriteHeader(http.StatusOK)
		w.Write(value)
	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServerIsFailedStatus handles the HTTP request to check if a server is failed within a cluster.
// @Summary Check if a server is failed
// @Description Checks if a specified server within a cluster is in a failed state.
// @Tags Database
// @Produce text/plain
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string false "Server Port"
// @Success 200 {string} string "200 -Server is failed!"
// @Failure 500 {string} string "500 -Server is not Failed!" or "500 -No valid server!" or "500 -No cluster!"
// @Router /api/clusters/{clusterName}/servers/{serverName}/is-failed [get]
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/is-failed [get]
func (repman *ReplicationManager) handlerMuxServerIsFailedStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		var node *cluster.ServerMonitor
		if v, ok := vars["serverPort"]; ok && v != "" {
			node = mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		} else {
			node = mycluster.GetServerFromName(vars["serverName"])
		}
		if node == nil {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("500 -No valid server!"))
			return
		}

		if node.IsFailed() {
			w.Write([]byte("200 -Server is failed!"))
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("500 -Server is not Failed!"))
		}
	} else {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("500 -No cluster!"))
		return
	}
}

// handlerMuxServerIsSlaveErrorStatus handles the HTTP request to check if a server is in slave error state within a cluster.
// @Summary Check if a server is in slave error state
// @Description Checks if a specified server within a cluster is in a slave error state.
// @Tags Database
// @Produce text/plain
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string false "Server Port"
// @Success 200 {string} string "200 -Server is in Slave Error state!"
// @Failure 500 {string} string "500 -Server is not in Slave Error state!" or "500 -No valid server!" or "500 -No cluster!"
// @Router /api/clusters/{clusterName}/servers/{serverName}/is-slave-error [get]
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/is-slave-error [get]
func (repman *ReplicationManager) handlerMuxServerIsSlaveErrorStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		var node *cluster.ServerMonitor
		if v, ok := vars["serverPort"]; ok && v != "" {
			node = mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		} else {
			node = mycluster.GetServerFromName(vars["serverName"])
		}
		if node == nil {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("500 -No valid server!"))
			return
		}

		if node.IsSlaveError() {
			w.Write([]byte("200 -Server is in Slave Error state!"))
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("500 -Server is not in Slave Error state!"))
		}
	} else {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("500 -No cluster!"))
		return
	}
}

// handlerMuxServerIsSlaveStopStatus handles the HTTP request to check if a server replication is in OFF state for both IO and SQL thread within a cluster.
// @Summary Check if a server is in slave Stop state
// @Description Checks if a specified server within a cluster is in a slave Stop state.
// @Tags Database
// @Produce text/plain
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string false "Server Port"
// @Success 200 {string} string "200 -Server is in Slave Stop state!"
// @Failure 500 {string} string "500 -Server is not in Slave Stop state!" or "500 -No valid server!" or "500 -No cluster!"
// @Router /api/clusters/{clusterName}/servers/{serverName}/is-slave-stopped [get]
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/is-slave-stopped [get]
func (repman *ReplicationManager) handlerMuxServerIsSlaveStopStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		var node *cluster.ServerMonitor
		if v, ok := vars["serverPort"]; ok && v != "" {
			node = mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		} else {
			node = mycluster.GetServerFromName(vars["serverName"])
		}
		if node == nil {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("500 -No valid server!"))
			return
		}

		if _, err := node.GetSlaveStatus(node.ReplicationSourceName); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("500 -Replication not found!"))
			return
		}

		if !node.IsSQLThreadRunning() && !node.IsIOThreadRunning() {
			w.Write([]byte("200 -Server IO and SQL Threads are stopped!"))
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("500 -Server replication still has thread running!"))
		}
	} else {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("500 -No cluster!"))
		return
	}
}

// handlerMuxServerIsSlaveLateStatus handles the HTTP request to check if a server is in slave late state within a cluster.
// @Summary Check if server is in Slave Late state
// @Description Checks if the specified server within the cluster is in a "Slave Late" state.
// @Tags replication
// @Produce plain
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string false "Server Port"
// @Success 200 {string} string "200 -Server is in Slave Late state!"
// @Failure 500 {string} string "500 -No valid server!" "500 -Server is not in Slave Late state!" "500 -No cluster!"
// @Router /api/clusters/{clusterName}/servers/{serverName}/is-slave-late [get]
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/is-slave-late [get]
func (repman *ReplicationManager) handlerMuxServerIsSlaveLateStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		var node *cluster.ServerMonitor
		if v, ok := vars["serverPort"]; ok && v != "" {
			node = mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		} else {
			node = mycluster.GetServerFromName(vars["serverName"])
		}
		if node == nil {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("500 -No valid server!"))
			return
		}

		if node.IsSlaveLate() {
			w.Write([]byte("200 -Server is in Slave Late state!"))
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("500 -Server is not in Slave Late state!"))
		}
	} else {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("500 -No cluster!"))
		return
	}
}

// handlerMuxServerIsStandAloneStatus handles the HTTP request to check if a server is in standalone state within a cluster.
// @Summary Check if a server is in standalone state
// @Description Checks if a specified server within a cluster is in a standalone state.
// @Tags Database
// @Produce text/plain
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string false "Server Port"
// @Success 200 {string} string "200 -Server is in Standalone state!"
// @Failure 500 {string} string "500 -Server is not in Standalone state!" or "500 -No valid server!" or "500 -No cluster!"
// @Router /api/clusters/{clusterName}/servers/{serverName}/is-standalone [get]
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/is-standalone [get]
func (repman *ReplicationManager) handlerMuxServerIsStandAloneStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		var node *cluster.ServerMonitor
		if v, ok := vars["serverPort"]; ok && v != "" {
			node = mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		} else {
			node = mycluster.GetServerFromName(vars["serverName"])
		}
		if node == nil {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("500 -No valid server!"))
			return
		}

		if node.IsStandAlone() {
			w.Write([]byte("200 -Server is in Standalone state!"))
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("500 -Server is not in Standalone state!"))
		}
	} else {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("500 -No cluster!"))
		return
	}
}

// handlerMuxQueryKillQuery handles the HTTP request to kill a query on a specific server within a cluster.
// @Summary Kill a query on a server
// @Description Kills a query identified by its digest on a specified server within a cluster.
// @Tags DatabaseQueries
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param queryDigest path string true "Query Digest"
// @Success 200 {string} string "Query killed successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/queries/{queryDigest}/actions/kill-query [get]
func (repman *ReplicationManager) handlerMuxQueryKillQuery(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			node.KillQuery(vars["queryDigest"])
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxQueryKillThread handles the HTTP request to kill a thread on a specific server within a cluster.
// @Summary Kill a thread on a server
// @Description Kills a thread identified by its digest on a specified server within a cluster.
// @Tags DatabaseQueries
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param queryDigest path string true "Query Digest"
// @Success 200 {string} string "Query killed successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/queries/{queryDigest}/actions/kill-thread [get]
func (repman *ReplicationManager) handlerMuxQueryKillThread(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			node.KillThread(vars["queryDigest"])
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxQueryExplainPFS handles the HTTP request to explain a query using PFS on a specific server within a cluster.
// @Summary Explain a query using PFS on a server
// @Description Explains a query identified by its digest on a specified server within a cluster using PFS.
// @Tags DatabaseQueries
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param queryDigest path string true "Query Digest"
// @Success 200 {object} map[string]interface{} "Query explained successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Encoding error"
// @Router /api/clusters/{clusterName}/servers/{serverName}/queries/{queryDigest}/actions/explain-pfs [get]
func (repman *ReplicationManager) handlerMuxQueryExplainPFS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {

			e := json.NewEncoder(w)
			e.SetIndent("", "\t")
			l, _ := node.GetQueryExplainPFS(vars["queryDigest"])
			err := e.Encode(l)
			if err != nil {
				http.Error(w, "Encoding error", 500)
				return
			}
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxQueryExplainSlowLog handles the HTTP request to explain a query using the slow log on a specific server within a cluster.
// @Summary Explain a query using the slow log on a server
// @Description Explains a query identified by its digest on a specified server within a cluster using the slow log.
// @Tags DatabaseQueries
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param queryDigest path string true "Query Digest"
// @Success 200 {object} map[string]interface{} "Query explained successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Encoding error"
// @Router /api/clusters/{clusterName}/servers/{serverName}/queries/{queryDigest}/actions/explain-slowlog [get]
func (repman *ReplicationManager) handlerMuxQueryExplainSlowLog(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			e := json.NewEncoder(w)
			e.SetIndent("", "\t")
			l, _ := node.GetQueryExplainSlowLog(vars["queryDigest"])
			err := e.Encode(l)
			if err != nil {
				http.Error(w, "Encoding error", 500)
				return
			}
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxQueryExplainPFSCached returns the persisted explain plan for a single
// digest from the on-disk cache.  No live DB query is issued.
// @Summary Get cached EXPLAIN plan for a PFS digest
// @Description Returns the explain plan that was captured at snapshot time for the given digest.
// @Tags DatabaseQueries
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param queryDigest path string true "Query Digest"
// @Success 200 {object} cluster.PFSExplainRecord "Cached explain plan"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "Digest not found in explain cache"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Encoding error"
// @Router /api/clusters/{clusterName}/servers/{serverName}/queries/{queryDigest}/actions/explain-pfs-cached [get]
func (repman *ReplicationManager) handlerMuxQueryExplainPFSCached(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}
	node := mycluster.GetServerFromName(vars["serverName"])
	if node == nil {
		http.Error(w, "Server Not Found", 500)
		return
	}
	rec, err := node.GetCachedExplainPFS(vars["queryDigest"])
	if err != nil {
		http.Error(w, "Digest not found in explain cache", http.StatusNotFound)
		return
	}
	e := json.NewEncoder(w)
	e.SetIndent("", "\t")
	if encErr := e.Encode(rec); encErr != nil {
		http.Error(w, "Encoding error", 500)
	}
}

// handlerMuxQueryExplainPFSCachedAll returns all persisted explain plans for a server,
// sorted by digest text.  Useful for bulk export or UI listing.
// @Summary List all cached EXPLAIN plans for a server
// @Description Returns every explain plan stored in the server's on-disk PFS explain cache.
// @Tags DatabaseQueries
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {array} cluster.PFSExplainRecord "All cached explain plans"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Encoding error"
// @Router /api/clusters/{clusterName}/servers/{serverName}/queries/explain-pfs-cached [get]
func (repman *ReplicationManager) handlerMuxQueryExplainPFSCachedAll(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}
	node := mycluster.GetServerFromName(vars["serverName"])
	if node == nil {
		http.Error(w, "Server Not Found", 500)
		return
	}
	e := json.NewEncoder(w)
	e.SetIndent("", "\t")
	if encErr := e.Encode(node.GetAllCachedExplainPFS()); encErr != nil {
		http.Error(w, "Encoding error", 500)
	}
}

// handlerMuxQueryAnalyzePFS handles the HTTP request to analyze a query using PFS on a specific server within a cluster.
// @Summary Analyze a query using PFS on a server
// @Description Analyzes a query identified by its digest on a specified server within a cluster using PFS.
// @Tags DatabaseQueries
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param queryDigest path string true "Query Digest"
// @Success 200 {string} string "Query analyzed successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/queries/{queryDigest}/actions/analyze-pfs [get]
func (repman *ReplicationManager) handlerMuxQueryAnalyzePFS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			node.GetQueryAnalyzePFS(vars["queryDigest"])
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxQueryAnalyzeSlowLog handles the HTTP request to analyze a query using the slow log on a specific server within a cluster.
// @Summary Analyze a query using the slow log on a server
// @Description Analyzes a query identified by its digest on a specified server within a cluster using the slow log.
// @Tags DatabaseQueries
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param queryDigest path string true "Query Digest"
// @Success 200 {string} string "Query analyzed successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/queries/{queryDigest}/actions/analyze-slowlog [get]
func (repman *ReplicationManager) handlerMuxQueryAnalyzeSlowLog(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			node.GetQueryAnalyzeSlowLog(vars["queryDigest"])
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerStop handles the HTTP request to stop a server within a cluster.
// @Summary Stop a server
// @Description Stops a specified server within a cluster.
// @Tags DatabaseActions
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Server stopped successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/stop [get]
func (repman *ReplicationManager) handlerMuxServerStop(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			mycluster.StopDatabaseService(node)
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerBackupPhysical handles the HTTP request to perform a physical backup on a specific server within a cluster.
// @Summary Perform a physical backup on a server
// @Description Initiates a physical backup on a specified server within a cluster.
// @Tags DatabaseBackup
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Backup initiated successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/backup-physical [get]
func (repman *ReplicationManager) handlerMuxServerBackupPhysical(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			node.JobBackupPhysical()
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerBackupLogical handles the HTTP request to perform a logical backup on a specific server within a cluster.
// @Summary Perform a logical backup on a server
// @Description Initiates a logical backup on a specified server within a cluster.
// @Tags DatabaseBackup
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Backup initiated successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/backup-logical [get]
func (repman *ReplicationManager) handlerMuxServerBackupLogical(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			go node.JobBackupLogical(context.Background())
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerOptimize handles the HTTP request to optimize a server within a cluster.
// @Summary Optimize a server
// @Description Optimizes a specified server within a cluster.
// @Tags DatabaseActions
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Server optimized successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/optimize [get]
func (repman *ReplicationManager) handlerMuxServerOptimize(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			node.JobOptimize()
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerUpgradeSystemTables queues the upgrade of a server's system tables (#2022).
// @Summary Upgrade the system tables of a server
// @Description Queues the mariadbupgrade task: the server's jobs container runs mariadb-upgrade (mysql_upgrade on older releases) --upgrade-system-tables with the tool of the server's own release, without writing to the binary log; the outcome is the task's job. Refused for MySQL 8.0.16 and later (they upgrade at start) and PostgreSQL.
// @Tags DatabaseActions
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Upgrade of the system tables queued"
// @Failure 403 {string} string "No valid ACL"
// @Failure 409 {string} string "Refused: the reason (server down, MySQL 8.0.16+, PostgreSQL, task already queued)"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/upgrade-system-tables [post]
func (repman *ReplicationManager) handlerMuxServerUpgradeSystemTables(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}
	node := mycluster.GetServerFromName(vars["serverName"])
	if node == nil {
		http.Error(w, "Server Not Found", 500)
		return
	}
	if _, err := node.JobMariadbUpgrade(); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("Upgrade of the system tables queued"))
}

// handlerMuxServerReseedFromBackup reseeds a server from a chosen logical backup.
// @Summary Reseed a server from a chosen backup
// @Description Reseeds the server from the logical backup backupID (mysqldump, splitdump or mydumper), a discovered one included: its artifact is restored and replication restarts from the position it holds. Refused for a backup not found, not logical, not completed, without a replication position, missing, for the primary, or while a backup of the cluster is running. A registered (discovered) backup is also refused when its last verification of its current file failed and, while backup-verification-registered-proven is on, unless that last verification is a passed test restore of the file: an integrity verification does not satisfy it, and neither does the verification of an archived copy. A backup kept only in its restic archive is fetched from the snapshot the catalogue records for it into a work directory of the server backup directory (never to its destination, which a newer backup may own), read as a restore reads it (an encrypted one decrypted with its integrity sidecar checked first, and the database password history), and checked against its record and against the binary logs of the primary before the reseed starts: the request returns once that is done, after the fetch. That read and those checks are not an integrity verification run and not a test restore. For such a backup only, the selected backup is restored or the request is refused (no other backup is taken in its place), and a position the primary binary logs do not cover is refused; it is also refused when it is kept only in an archive plugin's archive, when it is encrypted with a key no password of the cluster opens, and while backup-load-script is set, because the script is not told which backup to restore. A backup kept on disk is restored from the path recorded for it when the job runs, and two limits of that path are unchanged by the archive support: its position is not checked against the binary logs of the primary (a position the primary no longer serves is accepted, and the replica may then stop on a replication error), and a file that is gone between the request and the job is not refused: the job resolves a backup as the default reseed does, so another backup than the selected one can be restored.
// @Description Required grant: db-restore
// @Tags DatabaseActions
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param backupID path string true "Backup ID"
// @Success 200 {object} map[string]interface{} "Reseed started"
// @Failure 400 {string} string "Backup not usable (not completed, no replication position, missing, not logical, not a backup, changed since registered, registered and its last verification failed or not a passed test restore while backup-verification-registered-proven is on, archived only and not fetchable or not matching its record, archived only while backup-load-script is set, archived only and its position not served by the primary) or the server is the primary"
// @Failure 403 {string} string "No valid ACL, or no db-restore grant"
// @Failure 404 {string} string "Backup not found"
// @Failure 409 {string} string "A backup of the cluster is running"
// @Failure 500 {string} string "Cluster or server not found, or reseed not started"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/reseed/backup/{backupID} [post]
func (repman *ReplicationManager) handlerMuxServerReseedFromBackup(w http.ResponseWriter, r *http.Request) {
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
	// the reseed replaces the server's data: db-restore, checked here as well (the ACL rules
	// fall back to a shorter rule when the more specific /actions/reseed/ one denies)
	if u, ok := repman.requestACLUser(r, mycluster); !ok || !u.Grants[config.GrantDBRestore] {
		http.Error(w, "No db-restore grant", http.StatusForbidden)
		return
	}
	node := mycluster.GetServerFromName(vars["serverName"])
	if node == nil {
		http.Error(w, "Server Not Found", http.StatusInternalServerError)
		return
	}
	backupID, err := strconv.ParseInt(strings.TrimSpace(vars["backupID"]), 10, 64)
	if err != nil {
		http.Error(w, "Invalid backup ID", http.StatusBadRequest)
		return
	}
	if err := mycluster.ReseedFromBackupID(node, backupID); err != nil {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Reseed of %s from backup %d not started: %s", node.URL, backupID, err)
		status := http.StatusBadRequest
		switch {
		case errors.Is(err, cluster.ErrBackupNotFound):
			status = http.StatusNotFound
		case errors.Is(err, cluster.ErrBackupInProgress):
			status = http.StatusConflict
		}
		http.Error(w, err.Error(), status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]interface{}{"id": backupID, "server": node.URL, "message": "Reseed started"}); err != nil {
		http.Error(w, "Encoding error", http.StatusInternalServerError)
	}
}

// handlerMuxServerReseed handles the HTTP request to reseed a server within a cluster.
// @Summary Reseed a server
// @Description Reseeds a specified server within a cluster using the specified backup method.
// @Tags DatabaseBackup
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param backupMethod path string true "Backup Method"
// @Success 202 {string} string "Reseed queued successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Error reseed logical backup" or "Error reseed physical backup"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/reseed/{backupMethod} [get]
func (repman *ReplicationManager) handlerMuxServerReseed(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			if vars["backupMethod"] == "logicalbackup" {
				err := node.JobReseedLogicalBackup(r.Context(), "default")
				if err != nil {
					mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "logical reseed restore failed %s", err)
					http.Error(w, "Error reseed logical backup", 500)
					return
				}
			}
			if vars["backupMethod"] == "logicalmaster" {
				err := node.RejoinDirectDump()
				if err != nil {
					mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "direct reseed restore failed %s", err)
				}
			}
			if vars["backupMethod"] == "physicalbackup" {
				err := node.JobReseedPhysicalBackup("default")
				if err != nil {
					mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "physical reseed restore failed %s", err)
				}
			}

		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerPITR handles the HTTP request to perform a point-in-time recovery (PITR) on a specific server within a cluster.
// @Summary Perform a point-in-time recovery on a server
// @Description Initiates a point-in-time recovery on a specified server within a cluster.
// @Tags DatabaseBackup
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {object} ApiResponse "PITR initiated successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Decode error" or "PITR error"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/pitr [post]
func (repman *ReplicationManager) handlerMuxServerPITR(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			var formPit backupmgr.PointInTimeMeta
			// This will always true for making standalone
			formPit.IsInPITR = true
			err := json.NewDecoder(r.Body).Decode(&formPit)
			if err != nil {
				http.Error(w, fmt.Sprintf("Decode error :%s", err.Error()), http.StatusInternalServerError)
				return
			}

			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Requesting PITR on node %s", node.URL)

			err = node.ReseedPointInTime(formPit)
			if err != nil {
				mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "PITR on %s failed, err: %s", node.URL, err.Error())
				mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "PITR on %s failed, err: %s", node.URL, err.Error())
				http.Error(w, fmt.Sprintf("PITR error :%s", err.Error()), http.StatusInternalServerError)
				return
			} else {
				mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "PITR on %s finished successfully", node.URL)
				mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "PITR on %s finished successfully", node.URL)
			}

			marshal, err := json.MarshalIndent(formPit, "", "\t")
			if err != nil {
				http.Error(w, fmt.Sprintf("Encode error :%s", err.Error()), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(ApiResponse{Data: string(marshal), Success: true})
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerReseedCancel handles the HTTP request to cancel a reseed task on a specific server within a cluster.
// @Summary Cancel a reseed task on a server
// @Description Cancels a reseed task identified by its name on a specified server within a cluster.
// @Tags DatabaseBackup
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param task path string true "Task Name"
// @Success 200 {string} string "Task canceled successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Error canceling task"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/reseed-cancel [get]
func (repman *ReplicationManager) handlerMuxServerReseedCancel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			tasks := []string{"reseedmariabackup", "reseedxtrabackup", "flashbackmariabackup", "flashbackxtrabackup"}
			err := node.JobsCancelTasks(false, tasks...)
			if err != nil {
				http.Error(w, fmt.Sprintf("Error canceling %s task: %s", vars["task"], err.Error()), 500)
			}
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerBackupErrorLog handles the HTTP request to perform a backup of the error log on a specific server within a cluster.
// @Summary Perform a backup of the error log on a server
// @Description Initiates a backup of the error log on a specified server within a cluster.
// @Tags DatabaseLogs
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Backup initiated successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/backup-error-log [get]
func (repman *ReplicationManager) handlerMuxServerBackupErrorLog(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			node.JobBackupErrorLog()
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerBackupSlowQueryLog handles the HTTP request to perform a backup of the slow query log on a specific server within a cluster.
// @Summary Perform a backup of the slow query log on a server
// @Description Initiates a backup of the slow query log on a specified server within a cluster.
// @Tags DatabaseLogs
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Backup initiated successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/backup-slowquery-log [get]
func (repman *ReplicationManager) handlerMuxServerBackupSlowQueryLog(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			node.JobBackupSlowQueryLog()
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerMaintenance handles the HTTP request to toggle maintenance mode on a specific server within a cluster.
// @Summary Toggle maintenance mode on a server
// @Description Toggles the maintenance mode on a specified server within a cluster.
// @Description Maintenance mode is durable: it is written to the cluster's
// @Description dynamic configuration and restored on process restart or config
// @Description reload, so a server stays excluded from proxy routing and failover
// @Description election until maintenance is explicitly cleared. Requires
// @Description monitoring-save-config=true (the default) to survive a restart.
// @Tags DatabaseMaintenance
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Maintenance mode toggled successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/maintenance [get]
func (repman *ReplicationManager) handlerMuxServerMaintenance(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			mycluster.SwitchServerMaintenance(node.ServerID)
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerSetMaintenance handles the HTTP request to set a server to maintenance mode.
// @Summary Set a server to maintenance mode
// @Description Sets a specified server within a cluster to maintenance mode.
// @Description Maintenance mode is durable: it is written to the cluster's
// @Description dynamic configuration and restored on process restart or config
// @Description reload, so the server stays excluded from proxy routing and
// @Description failover election until maintenance is explicitly cleared.
// @Description Requires monitoring-save-config=true (the default) to survive a
// @Description restart.
// @Tags DatabaseMaintenance
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Server set to maintenance mode successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/set-maintenance [get]
func (repman *ReplicationManager) handlerMuxServerSetMaintenance(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			node.SetMaintenance()
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerDelMaintenance handles the HTTP request to delete maintenance mode on a specific server within a cluster.
// @Summary Delete maintenance mode on a server
// @Description Deletes the maintenance mode on a specified server within a cluster.
// @Description Also clears the durable maintenance membership, so the server does
// @Description not come back into maintenance on the next process restart or
// @Description config reload.
// @Tags DatabaseMaintenance
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Maintenance mode deleted successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/del-maintenance [get]
func (repman *ReplicationManager) handlerMuxServerDelMaintenance(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			node.DelMaintenance()
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerSwitchover handles the HTTP request to perform a switchover on a specific server within a cluster.
// @Summary Perform a switchover on a server
// @Description Initiates a switchover on a specified server within a cluster.
// @Tags DatabaseTopology
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Switchover initiated successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Master failed, cannot initiate switchover"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/switchover [get]
func (repman *ReplicationManager) handlerMuxServerSwitchover(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Rest API receive switchover request")
			if err := mycluster.Switchover(node.URL, true); err != nil {
				mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Master failed, cannot initiate switchover")
				http.Error(w, "Leader is failed can not promote", http.StatusBadRequest)
				return
			}
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerSetPrefered handles the HTTP request to set a server as preferred within a cluster.
// @Summary Set a server as preferred
// @Description Sets a specified server within a cluster as preferred.
// @Tags DatabaseTopology
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Server set as preferred successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/set-prefered [get]
func (repman *ReplicationManager) handlerMuxServerSetPrefered(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Rest API receive set node as prefered request")
			mycluster.AddPrefMaster(node)
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerSetUnrated handles the HTTP request to set a server as unrated within a cluster.
// @Summary Set a server as unrated
// @Description Sets a specified server within a cluster as unrated.
// @Tags DatabaseTopology
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Server set as unrated successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/set-unrated [get]
func (repman *ReplicationManager) handlerMuxServerSetUnrated(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Rest API receive set node as unrated request")
			mycluster.RemovePrefMaster(node)
			mycluster.RemoveIgnoreSrv(node)
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerSetIgnored handles the HTTP request to set a server as ignored within a cluster.
// @Summary Set a server as ignored
// @Description Sets a specified server within a cluster as ignored.
// @Tags DatabaseTopology
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Server set as ignored successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/set-ignored [get]
func (repman *ReplicationManager) handlerMuxServerSetIgnored(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Rest API receive request: set node as ignored")
			mycluster.AddIgnoreSrv(node)
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerWaitInnoDBPurge handles the HTTP request to wait for InnoDB purge on a specific server within a cluster.
// @Summary Wait for InnoDB purge on a server
// @Description Waits for InnoDB purge on a specified server within a cluster.
// @Tags DatabaseActions
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "InnoDB purge completed successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Error waiting for InnoDB purge"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/wait-innodb-purge [get]
func (repman *ReplicationManager) handlerWaitInnoDBPurge(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			err := node.WaitInnoDBPurge()
			if err != nil {
				http.Error(w, err.Error(), 500)
			}
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}

}

// handlerMuxServerSwitchReadOnly handles the HTTP request to toggle read-only mode on a specific server within a cluster.
// @Summary Toggle read-only mode on a server
// @Description Toggles the read-only mode on a specified server within a cluster.
// @Tags DatabaseActions
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Read-only mode toggled successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/toggle-read-only [get]
func (repman *ReplicationManager) handlerMuxServerSwitchReadOnly(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			node.SwitchReadOnly()
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerSwitchMetaDataLocks handles the HTTP request to toggle metadata locks on a specific server within a cluster.
// @Summary Toggle metadata locks on a server
// @Description Toggles the metadata locks on a specified server within a cluster.
// @Tags DatabaseActions
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Metadata locks toggled successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/toggle-meta-data-locks [get]
func (repman *ReplicationManager) handlerMuxServerSwitchMetaDataLocks(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			node.SwitchMetaDataLocks()
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerSwitchQueryResponseTime handles the HTTP request to toggle query response time on a specific server within a cluster.
// @Summary Toggle query response time on a server
// @Description Toggles the query response time on a specified server within a cluster.
// @Tags DatabaseActions
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Query response time toggled successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/toggle-query-response-time [get]
func (repman *ReplicationManager) handlerMuxServerSwitchQueryResponseTime(w http.ResponseWriter, r *http.Request) {

	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			node.SwitchQueryResponseTime()
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerSwitchSqlErrorLog handles the HTTP request to toggle SQL error log on a specific server within a cluster.
// @Summary Toggle SQL error log on a server
// @Description Toggles the SQL error log on a specified server within a cluster.
// @Tags DatabaseLogs
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "SQL error log toggled successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/toggle-sql-error-log [get]
func (repman *ReplicationManager) handlerMuxServerSwitchSqlErrorLog(w http.ResponseWriter, r *http.Request) {

	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			node.SwitchSqlErrorLog()
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerStartSlave handles the HTTP request to start the slave on a specific server within a cluster.
// @Summary Start the slave on a server
// @Description Starts the replication of a server: the channel of its cluster's replication-source-name, or, on a child cluster's master, its links from the parent cluster (each by its name). Answers the channels started; a failure is an error answer and the state WARN0373.
// @Tags DatabaseReplication
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Slave started successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/start-slave [get]
func (repman *ReplicationManager) handlerMuxServerStartSlave(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			// the channel the server really replicates through, the parent's for a child master
			// (OperatorLinks); a failure is an error answer and WARN0373, never dropped
			channels, err := node.OperatorLinkAction(true)
			if errors.Is(err, cluster.ErrNoOperatorLink) {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			writeArchiveJSON(w, map[string][]string{"channels": channels})
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerStopSlave handles the HTTP request to stop the slave on a specific server within a cluster.
// @Summary Stop the slave on a server
// @Description Stops the replication of a server, link kept (T27): the channel of its cluster's replication-source-name, or, on a child cluster's master, its links from the parent cluster (each by its name). Answers the channels stopped; a failure is an error answer and the state WARN0373.
// @Tags DatabaseReplication
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Slave stopped successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/stop-slave [get]
func (repman *ReplicationManager) handlerMuxServerStopSlave(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			// the channel the server really replicates through, the parent's for a child master
			// (OperatorLinks); a failure is an error answer and WARN0373, never dropped
			channels, err := node.OperatorLinkAction(false)
			if errors.Is(err, cluster.ErrNoOperatorLink) {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			writeArchiveJSON(w, map[string][]string{"channels": channels})
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerResetSlaveAll handles the HTTP request to reset all slaves on a specific server within a cluster.
// @Summary Reset all slaves on a server
// @Description Resets all slaves on a specified server within a cluster.
// @Tags DatabaseReplication
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Slaves reset successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/reset-slave-all [get]
func (repman *ReplicationManager) handlerMuxServerResetSlaveAll(w http.ResponseWriter, r *http.Request) {

	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			node.ReplicationLink().Stop(cluster.LinkByOperator)
			node.ReplicationLink().Remove(cluster.LinkByOperator)
			node.SetSuspect() // For refreshing state
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerFlushLogs handles the HTTP request to flush logs on a specific server within a cluster.
// @Summary Flush logs on a server
// @Description Flushes the logs on a specified server within a cluster.
// @Tags DatabaseLogs
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Logs flushed successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/flush-logs [get]
func (repman *ReplicationManager) handlerMuxServerFlushLogs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			node.FlushLogs()
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerResetMaster handles the HTTP request to reset the master on a specific server within a cluster.
// @Summary Reset the master on a server
// @Description Resets the master on a specified server within a cluster.
// @Tags DatabaseReplication
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Master reset successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/reset-master [get]
func (repman *ReplicationManager) handlerMuxServerResetMaster(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			node.ResetMaster()
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerResetPFSQueries handles the HTTP request to reset PFS queries on a specific server within a cluster.
// @Summary Reset PFS queries on a server
// @Description Resets PFS queries on a specified server within a cluster.
// @Tags DatabaseQueries
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "PFS queries reset successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/reset-pfs-queries [get]
func (repman *ReplicationManager) handlerMuxServerResetPFSQueries(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			node.ResetPFSQueries()
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxSwitchSlowQueryCapture handles the HTTP request to toggle slow query capture on a specific server within a cluster.
// @Summary Toggle slow query capture on a server
// @Description Toggles the slow query capture on a specified server within a cluster.
// @Tags DatabaseQueries
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Slow query capture toggled successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/toggle-slow-query-capture [get]
func (repman *ReplicationManager) handlerMuxSwitchSlowQueryCapture(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			node.SwitchSlowQueryCapture()
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxSwitchPFSSlowQuery handles the HTTP request to toggle PFS slow query capture on a specific server within a cluster.
// @Summary Toggle PFS slow query capture on a server
// @Description Toggles the PFS slow query capture on a specified server within a cluster.
// @Tags DatabaseQueries
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "PFS slow query capture toggled successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/toggle-pfs-slow-query [get]
func (repman *ReplicationManager) handlerMuxSwitchPFSSlowQuery(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			node.SwitchSlowQueryCapturePFS()
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxSwitchSlowQuery handles the HTTP request to toggle slow query on a specific server within a cluster.
// @Summary Toggle slow query on a server
// @Description Toggles the slow query on a specified server within a cluster.
// @Tags DatabaseQueries
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Slow query toggled successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/toggle-slow-query [get]
func (repman *ReplicationManager) handlerMuxSwitchSlowQuery(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			node.SwitchSlowQuery()
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxSwitchSlowQueryTable handles the HTTP request to toggle slow query table mode on a specific server within a cluster.
// @Summary Toggle slow query table mode on a server
// @Description Toggles the slow query table mode on a specified server within a cluster.
// @Tags DatabaseQueries
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Slow query table mode toggled successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/toggle-slow-query-table [get]
func (repman *ReplicationManager) handlerMuxSwitchSlowQueryTable(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			node.SwitchSlowQueryCaptureMode()
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxSetLongQueryTime handles the HTTP request to set the long query time on a specific server within a cluster.
// @Summary Set long query time on a server
// @Description Sets the long query time on a specified server within a cluster.
// @Tags DatabaseQueries
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param queryTime path string true "Query Time"
// @Success 200 {string} string "Long query time set successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/set-long-query-time/{queryTime} [get]
func (repman *ReplicationManager) handlerMuxSetLongQueryTime(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			node.SetLongQueryTime(vars["queryTime"])
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerStart handles the HTTP request to start a server within a cluster.
// @Summary Start a server
// @Description Starts a specified server within a cluster.
// @Tags DatabaseActions
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param cfgAction path string false "Config Action (KEEP or FETCH). Empty string means default action from cluster config."
// @Success 200 {string} string "Server started successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/start [get]
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/start/{cfgAction} [get]
func (repman *ReplicationManager) handlerMuxServerStart(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			/*
			* Disclaimer:
			* - If prov-db-config-preserve is false, the preserved variables will not be used
			* - If prov-db-config-preserve is true: For safety purpose all actions will not override the preserved variables listed in the cluster config
			* - The preserved variables can be fixed values or empty strings
			* - The preserved variables with empty strings will get the values from the current deployed config or variables in runtime
			* - Each time you change configurator tags, it will regenerate the preserved values
			* - The variables that are not set will be overridden by the configurator
			*
			* cfgAction:
			* - KEEP: No config fetch
			* - FETCH: Fetch config changes but keep config path
			* - OVERWRITE: Fetch config changes and overwrite config path
			* - Empty: Default action from cluster config
			*   - If ProvDBStartFetchConfig is true: fetch config changes
			*   - If ProvDBStartFetchConfig is false: no config fetch
			*   If cfgAction is not empty and not "KEEP" or "FETCH" or "OVERWRITE": return error
			*
			 */
			if strings.ToUpper(vars["cfgAction"]) == "KEEP" { // No config fetch
				if !node.HasNoConfigFetchCookie() {
					node.SetNoConfigFetchCookie()
				}
			} else if strings.ToUpper(vars["cfgAction"]) == "FETCH" { // Fetch config changes but keep config path
				if node.HasNoConfigFetchCookie() {
					node.DelNoConfigFetchCookie()
				}
			} else if strings.ToUpper(vars["cfgAction"]) == "OVERWRITE" { // Fetch config changes and overwrite config path
				if node.HasNoConfigFetchCookie() {
					node.DelNoConfigFetchCookie() // Fetch config changes
				}
				if node.HasConfigPathCookie() {
					node.DelConfigPathCookie() // Overwrite config path
				}
			} else if vars["cfgAction"] == "" {
				node.CheckNeedConfigFetch()
			} else { // If cfgAction is not empty and not "KEEP" or "FETCH" or "OVERWRITE"
				http.Error(w, "Invalid config action", http.StatusBadRequest)
				return
			}
			mycluster.StartDatabaseService(node)
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerRestart handles the HTTP request to restart a server within a cluster.
// @Summary Restart a server
// @Description Restarts a specified server within a cluster (queues restart asynchronously), optionally on a specific node and/or specific resource ID. Only OpenSVC orchestrator is supported. Only 'container#jobs' is allowed for rid parameter.
// @Tags DatabaseActions
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param node query string false "Node Agent (default: server's agent, use * for all nodes)"
// @Param rid query string false "Resource ID. Only 'container#jobs' is allowed. Empty restarts entire service."
// @Success 200 {object} map[string]interface{} "Restart queued successfully"
// @Failure 400 {string} string "Invalid rid parameter"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "Cluster Not Found or Server Not Found"
// @Failure 501 {string} string "Orchestrator not supported"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/restart [post]
func restartSupportedForOrchestrator(orchestrator string) bool {
	return orchestrator == config.ConstOrchestratorOpenSVC || orchestrator == config.ConstOrchestratorKubernetes
}

func (repman *ReplicationManager) handlerMuxServerRestart(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Content-Type", "application/json")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "Cluster Not Found"})
		return
	}

	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]string{"error": "No valid ACL"})
		return
	}

	// CheckRestartContainerCookies (cluster_chk.go), the monitoring-loop
	// consumer of the cookie this handler sets below, already dispatches
	// generically through RestartDatabaseService (cluster/prov.go) with no
	// orchestrator gate of its own -- RestartDatabaseService has had a
	// Kubernetes branch since #1497's image-pull-policy work, but this
	// handler blocking Kubernetes here meant the cookie never got set, so
	// that branch was never actually reachable through the API (confirmed
	// live: a genuine gap, not by design).
	if !restartSupportedForOrchestrator(mycluster.GetOrchestrator()) {
		w.WriteHeader(http.StatusNotImplemented)
		json.NewEncoder(w).Encode(map[string]string{"error": "Restart is only supported for OpenSVC and Kubernetes orchestrators"})
		return
	}

	node := mycluster.GetServerFromName(vars["serverName"])
	if node == nil {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "Server Not Found"})
		return
	}

	// Get optional node parameter from query string (defaults to server's agent)
	nodeParam := r.URL.Query().Get("node")
	if nodeParam == "" {
		nodeParam = node.Agent
	}

	// Get optional rid parameter from query string (empty string means restart entire service)
	ridParam := r.URL.Query().Get("rid")

	// Validate rid parameter - only allow container#jobs
	if ridParam != "" && ridParam != cluster.RestartRidJobsContainer {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": fmt.Sprintf("Invalid rid parameter: only '%s' is allowed", cluster.RestartRidJobsContainer)})
		return
	}

	// Store parameters and set restart container cookie
	node.SetRestartParams(nodeParam, ridParam)
	err := node.SetRestartContainerCookie()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": fmt.Sprintf("Failed to set restart container cookie: %s", err)})
		return
	}

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"Restart queued for server %s (node: %s, rid: %s)", node.URL, nodeParam, ridParam)

	// Return success response
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"message": "Restart queued successfully",
		"server":  node.Name,
		"node":    nodeParam,
		"rid":     ridParam,
	})
}

// handlerMuxServerUpgrade performs a single-server database upgrade.
// For on-premise: sets innodb_fast_shutdown=0 while DB is running, then runs the
// upgrade script (which handles stop → package upgrade → start → mariadb-upgrade).
// For containers: runs StopDatabaseServiceClean + UpgradeDatabaseService.
// @Summary Upgrade a single database server
// @Tags DatabaseActions
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 202 {string} string "Upgrade started"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/upgrade [post]
func (repman *ReplicationManager) handlerMuxServerUpgrade(w http.ResponseWriter, r *http.Request) {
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
	node := mycluster.GetServerFromName(vars["serverName"])
	if node == nil {
		http.Error(w, "Server Not Found", http.StatusNotFound)
		return
	}

	go func() {
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
			"Upgrading database server %s", node.URL)

		// UpgradeDatabaseService (cluster/prov.go) owns every orchestrator-specific
		// step itself, OnPremise's SQL preamble included -- nothing left to do here
		// but trigger it and report the result.
		if err := mycluster.UpgradeDatabaseService(node); err != nil {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr,
				"Upgrade failed for %s: %s", node.URL, err)
			return
		}

		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
			"Upgrade completed for %s", node.URL)
	}()

	w.WriteHeader(http.StatusAccepted)
	w.Write([]byte("Upgrade started"))
}

func (repman *ReplicationManager) handlerMuxServerAbort(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Content-Type", "application/json")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "Cluster Not Found"})
		return
	}

	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]string{"error": "No valid ACL"})
		return
	}

	if mycluster.GetOrchestrator() != "opensvc" {
		w.WriteHeader(http.StatusNotImplemented)
		json.NewEncoder(w).Encode(map[string]string{"error": "Abort is only supported for OpenSVC orchestrator"})
		return
	}

	node := mycluster.GetServerFromName(vars["serverName"])
	if node == nil {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "Server Not Found"})
		return
	}

	err := mycluster.OpenSVCAbortDatabaseService(node)
	if err != nil {
		if errors.Is(err, cluster.ErrOpenSVCAbortNotSupported) {
			w.WriteHeader(http.StatusNotImplemented)
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": fmt.Sprintf("Failed to abort server service: %s", err)})
		return
	}

	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"message": "Abort requested successfully",
		"server":  node.Name,
	})
}

func (repman *ReplicationManager) handlerMuxServerClear(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Content-Type", "application/json")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "Cluster Not Found"})
		return
	}

	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]string{"error": "No valid ACL"})
		return
	}

	if mycluster.GetOrchestrator() != "opensvc" {
		w.WriteHeader(http.StatusNotImplemented)
		json.NewEncoder(w).Encode(map[string]string{"error": "Clear is only supported for OpenSVC orchestrator"})
		return
	}

	node := mycluster.GetServerFromName(vars["serverName"])
	if node == nil {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "Server Not Found"})
		return
	}

	nodeParam := r.URL.Query().Get("node")
	err := mycluster.OpenSVCClearDatabaseInstanceState(node, nodeParam)
	if err != nil {
		if errors.Is(err, cluster.ErrOpenSVCClearNotSupported) {
			w.WriteHeader(http.StatusNotImplemented)
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": fmt.Sprintf("Failed to clear server instance state: %s", err)})
		return
	}

	effectiveNode := nodeParam
	if effectiveNode == "" {
		effectiveNode = node.Agent
	}

	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"message": "Instance monitor state cleared successfully",
		"server":  node.Name,
		"node":    effectiveNode,
	})
}

// handlerMuxServerProvision handles the HTTP request to provision a server within a cluster.
// @Summary Provision a server
// @Description Provisions a specified server within a cluster.
// @Tags DatabaseProvision
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Server provisioned successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/provision [get]
func (repman *ReplicationManager) handlerMuxServerProvision(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			err := mycluster.InitDatabaseService(node)
			if err != nil {
				http.Error(w, "Failed to provision server", 500)
				return
			}

			if mycluster.GetSponsorEmail() != "" {
				err := node.CreateDBUserFromConfig("sponsor")
				if err != nil {
					mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Failed to create sponsor user: %s", err.Error())
				}
			}
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerUpdateOpensvcTemplate regenerates and pushes the OpenSVC service
// config for a single DB node without triggering a reprovision.
// @Summary Update OpenSVC template for a server
// @Description Regenerates the OpenSVC service config template for the specified server and pushes it to OpenSVC. Does not reprovision or restart the service.
// @Tags DatabaseProvision
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {object} map[string]string "Template refreshed successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or error message
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/update-opensvc-template [post]
func (repman *ReplicationManager) handlerMuxServerUpdateOpensvcTemplate(w http.ResponseWriter, r *http.Request) {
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
	if node == nil {
		http.Error(w, "Server Not Found", http.StatusInternalServerError)
		return
	}
	mycluster.ResolveDatabaseImage(false) // the rendered definition carries a release, not a pointer (#1862)
	if err := mycluster.OpenSVCUpdateDatabaseTemplate(node); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"message": "OpenSVC template refreshed successfully",
		"server":  node.Name,
	})
}

// handlerMuxServerUnprovision handles the HTTP request to unprovision a server within a cluster.
// @Summary Unprovision a server
// @Description Unprovisions a specified server within a cluster.
// @Tags DatabaseProvision
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Server unprovisioned successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/unprovision [get]
func (repman *ReplicationManager) handlerMuxServerUnprovision(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			mycluster.UnprovisionDatabaseService(node)
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServersIsMasterStatus handles the HTTP request to check if a server is a master within a cluster.
// @Summary Check if a server is a master
// @Description Checks if a specified server within a cluster is a master.
// @Tags Database
// @Produce text/plain
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "200 -Valid Master!"
// @Failure 500 {string} string "No cluster"
// @Failure 503 {string} string "503 -Not a Valid Master!"
// @Router /api/clusters/{clusterName}/servers/{serverName}/is-master [get]
func (repman *ReplicationManager) handlerMuxServersIsMasterStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		/*	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}*/
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil && mycluster.IsActive() && !mycluster.IsInFailover() && node.IsValidMasterCheck() {
			w.Write([]byte("200 -Valid Master!"))
			return
		} else {

			w.Write([]byte("503 -Not a Valid Master!"))
		}
	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServerNeedRestart handles the HTTP request to check if a server needs a restart.
// @Summary Check if a server needs a restart
// @Description Checks if a specified server within a cluster needs a restart.
// @Tags Database
// @Produce text/plain
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string true "Server Port"
// @Success 200 {string} string "200 -Need restart!"
// @Failure 500 {string} string "503 -Not a Valid Server!"
// @Failure 503 {string} string "503 -No restart needed!"
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/need-restart [get]
func (repman *ReplicationManager) handlerMuxServerNeedRestart(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {

		node := mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		proxy := mycluster.GetProxyFromURL(vars["serverName"] + ":" + vars["serverPort"])
		if node != nil && !node.IsDown() {
			if node.HasRestartCookie() {
				w.Write([]byte("200 -Need restart!"))
				return
			}
			w.Write([]byte("503 -No restart needed!"))
			http.Error(w, "Encoding error", http.StatusServiceUnavailable)
		} else if proxy != nil {
			if proxy.HasRestartCookie() {
				w.Write([]byte("200 -Need restart!"))
				return
			}
			w.Write([]byte("503 -No restart needed!"))
			http.Error(w, "No restart needed", http.StatusServiceUnavailable)
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("503 -Not a Valid Server!"))
		}

	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServerNeedReprov handles the HTTP request to check if a server needs re-provisioning.
// @Summary Check if a server needs re-provisioning
// @Description Checks if a specified server within a cluster needs re-provisioning.
// @Tags Database
// @Produce text/plain
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string true "Server Port"
// @Success 200 {string} string "200 -Need reprov!"
// @Failure 500 {string} string "503 -Not a Valid Server!"
// @Failure 503 {string} string "503 -No reprov needed!"
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/need-reprov [get]
func (repman *ReplicationManager) handlerMuxServerNeedReprov(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		node := mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		proxy := mycluster.GetProxyFromURL(vars["serverName"] + ":" + vars["serverPort"])
		if node != nil && !node.IsDown() {
			if node.HasReprovCookie() {
				w.Write([]byte("200 -Need restart!"))
				return
			}
			w.Write([]byte("503 -No reprov needed!"))
			http.Error(w, "Encoding error", http.StatusServiceUnavailable)
		} else if proxy != nil {
			if proxy.HasReprovCookie() {
				w.Write([]byte("200 -Need reprov!"))
				return
			}
			w.Write([]byte("503 -No reprov needed!"))
			http.Error(w, "No reprov needed", http.StatusServiceUnavailable)
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("503 -Not a Valid Server!"))
		}

	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServerNeedProv handles the HTTP request to check if a server needs provisioning.
// @Summary Check if a server needs provisioning
// @Description Checks if a specified server within a cluster needs provisioning.
// @Tags Database
// @Produce text/plain
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string true "Server Port"
// @Success 200 {string} string "200 -Need provisioning!"
// @Failure 500 {string} string "503 -Not a Valid Server!"
// @Failure 503 {string} string "503 -No provisioning needed!"
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/need-prov [get]
func (repman *ReplicationManager) handlerMuxServerNeedProv(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		node := mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		proxy := mycluster.GetProxyFromURL(vars["serverName"] + ":" + vars["serverPort"])
		if node != nil && !node.IsDown() {
			if node.HasProvisionCookie() {
				w.Write([]byte("200 -Need restart!"))
				return
			}
			w.Write([]byte("503 -No reprov needed!"))
			http.Error(w, "Encoding error", http.StatusServiceUnavailable)
		} else if proxy != nil {
			if proxy.HasProvisionCookie() {
				w.Write([]byte("200 -Need reprov!"))
				return
			}
			w.Write([]byte("503 -No reprov needed!"))
			http.Error(w, "No reprov needed", http.StatusServiceUnavailable)
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("503 -Not a Valid Server!"))
		}

	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServerNeedUnprov handles the HTTP request to check if a server needs unprovisioning.
// @Summary Check if a server needs unprovisioning
// @Description Checks if a specified server within a cluster needs unprovisioning.
// @Tags Database
// @Produce text/plain
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string true "Server Port"
// @Success 200 {string} string "200 -Need unprov!"
// @Failure 500 {string} string "503 -Not a Valid Server!"
// @Failure 503 {string} string "503 -No unprov needed!"
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/need-unprov [get]
func (repman *ReplicationManager) handlerMuxServerNeedUnprov(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		node := mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		proxy := mycluster.GetProxyFromURL(vars["serverName"] + ":" + vars["serverPort"])
		if node != nil && !node.IsDown() {
			if node.HasUnprovisionCookie() {
				w.Write([]byte("200 -Need restart!"))
				return
			}
			w.Write([]byte("503 -No reprov needed!"))
			http.Error(w, "Encoding error", http.StatusServiceUnavailable)
		} else if proxy != nil {
			if proxy.HasUnprovisionCookie() {
				w.Write([]byte("200 -Need reprov!"))
				return
			}
			w.Write([]byte("503 -No reprov needed!"))
			http.Error(w, "No reprov needed", http.StatusServiceUnavailable)
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("503 -Not a Valid Server!"))
		}

	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServerNeedStart handles the HTTP request to check if a server needs to start.
// @Summary Check if a server needs to start
// @Description Checks if a specified server within a cluster needs to start.
// @Tags Database
// @Produce text/plain
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string true "Server Port"
// @Success 200 {string} string "200 -Need start!"
// @Failure 500 {string} string "500 -No start needed!" or "500 -No valid server!" or "500 -No cluster!"
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/need-start [get]
func (repman *ReplicationManager) handlerMuxServerNeedStart(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		node := mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		proxy := mycluster.GetProxyFromURL(vars["serverName"] + ":" + vars["serverPort"])
		if node != nil {
			if node.HasWaitStartCookie() {
				w.Write([]byte("200 -Need start!"))
				node.DelWaitStartCookie()
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("500 -No start needed!"))

		} else if proxy != nil {
			if proxy.HasWaitStartCookie() {
				w.Write([]byte("200 -Need start!"))
				proxy.DelWaitStartCookie()
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("500 -No start needed!"))
			//http.Error(w, "No start needed", 501)
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("500 -No valid server!"))
		}

	} else {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("500 -No cluster!"))
		return
	}
}

// handlerMuxServerNeedStop handles the HTTP request to check if a server needs to stop.
// @Summary Check if a server needs to stop
// @Description Checks if a specified server within a cluster needs to stop.
// @Tags Database
// @Produce text/plain
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string true "Server Port"
// @Success 200 {string} string "200 -Need stop!"
// @Failure 500 {string} string "500 -No stop needed!" or "500 -No valid server!" or "500 -No cluster!"
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/need-stop [get]
func (repman *ReplicationManager) handlerMuxServerNeedStop(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		node := mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		proxy := mycluster.GetProxyFromURL(vars["serverName"] + ":" + vars["serverPort"])
		if node != nil && !node.IsDown() {
			if node.HasWaitStopCookie() {
				node.DelWaitStopCookie()
				w.Write([]byte("200 -Need stop!"))
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("500 -No stop needed!"))

		} else if proxy != nil {
			if proxy.HasWaitStopCookie() {
				w.Write([]byte("200 -Need stop!"))
				proxy.DelWaitStopCookie()
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("500 -No stop needed!"))
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("500 -No valid server!"))
		}

	} else {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("500 -No cluster!"))
		return
	}
}

// handlerMuxServerNeedConfigFetch handles the HTTP request to check if a server needs a config fetch.
// @Summary Check if a server needs a config fetch
// @Description Checks if a specified server within a cluster needs a config fetch.
// @Tags Database
// @Produce text/plain
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string true "Server Port"
// @Success 200 {string} string "200 -Need config fetch!"
// @Failure 500 {string} string "500 -No config fetch needed!" or "500 -No valid server!" or "500 -No cluster!"
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/need-config-fetch [get]
func (repman *ReplicationManager) handlerMuxServerNeedConfigFetch(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		node := mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		proxy := mycluster.GetProxyFromURL(vars["serverName"] + ":" + vars["serverPort"])
		if node != nil {
			if node.IsIgnored() {
				w.WriteHeader(http.StatusInternalServerError)
				w.Write([]byte("500 -No config fetch needed!"))
				return
			}

			if node.HasNoConfigFetchCookie() {
				mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Server %s:%s has no config fetch cookie, skip fetching new config.", vars["serverName"], vars["serverPort"])

				w.WriteHeader(http.StatusInternalServerError)
				w.Write([]byte("500 -No config fetch needed!"))
				return
			}
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Server %s:%s has no config fetch cookie, fetching new config.", vars["serverName"], vars["serverPort"])
			w.Write([]byte("200 -Need config fetch!"))
			return
		} else if proxy != nil {
			if proxy.IsIgnored() {
				w.WriteHeader(http.StatusInternalServerError)
				w.Write([]byte("500 -No config fetch needed!"))
				return
			}

			if proxy.HasNoConfigFetchCookie() {
				mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Proxy %s:%s has no config fetch cookie, skip fetching new config.", vars["serverName"], vars["serverPort"])
				w.WriteHeader(http.StatusInternalServerError)
				w.Write([]byte("500 -No config fetch needed!"))
				return
			}
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Proxy %s:%s has no config fetch cookie, fetching new config.", vars["serverName"], vars["serverPort"])
			w.Write([]byte("200 -Need config fetch!"))
			return
		} else {
			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Requesting config fetch check for invalid server %s:%s!", vars["serverName"], vars["serverPort"])
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("500 -No valid server!"))
			return
		}
	} else {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("500 -No cluster!"))
		return
	}
}

// handlerMuxServerNeedConfigRefresh handles the HTTP request to check if a server needs a config refresh.
// "Nothing to do", the answer of almost every poll, is a 204 with no body: a 500 there filled
// the access log with errors. Every caller takes only a 200 as "refresh" (the jobs CLI
// `job config-refresh`, the legacy CLI's needRefreshConfig, the OpenSVC moduleset script);
// a 500 stays for a real error (no cluster, no server).
// @Summary Check if a server needs a config refresh
// @Description Checks if a specified server within a cluster needs a config refresh.
// @Tags Database
// @Produce text/plain
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string true "Server Port"
// @Success 200 {string} string "200 -Need config refresh!"
// @Success 204 "No config refresh needed (no body)"
// @Failure 500 {string} string "500 -No valid server!" or "500 -No cluster!"
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/need-config-refresh [get]
func (repman *ReplicationManager) handlerMuxServerNeedConfigRefresh(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		node := mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		proxy := mycluster.GetProxyFromURL(vars["serverName"] + ":" + vars["serverPort"])
		if node != nil && !node.IsDown() {
			if node.HasConfigRefreshCookie() {
				w.Write([]byte("200 -Need config refresh!"))
				node.DelConfigRefreshCookie()
				return
			}
			w.WriteHeader(http.StatusNoContent)

		} else if proxy != nil && !proxy.IsDown() {
			if proxy.HasConfigRefreshCookie() {
				w.Write([]byte("200 -Need config refresh!"))
				proxy.DelConfigRefreshCookie()
				return
			}
			w.WriteHeader(http.StatusNoContent)
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("500 -No valid server!"))
		}

	} else {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("500 -No cluster!"))
		return
	}
}

// handlerMuxServerNeedRollingReprov handles the HTTP request to check if a cluster needs a rolling reprovision.
// @Summary Check if a cluster needs a rolling reprovision
// @Description Checks if a specified cluster needs a rolling reprovision.
// @Tags Database
// @Produce text/plain
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "200 -Need rolling reprov!"
// @Failure 500 {string} string "503 -No rolling reprov needed!" or "500 -No cluster"
// @Router /api/clusters/{clusterName}/need-rolling-reprov [get]
func (repman *ReplicationManager) handlerMuxServerNeedRollingReprov(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {

		if mycluster.HasRequestDBRollingReprov() {
			w.Write([]byte("200 -Need rolling reprov!"))
			return
		}
		w.Write([]byte("503 -No rooling reprov needed!"))
		http.Error(w, "Encoding error", http.StatusServiceUnavailable)

	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServerNeedRollingRestart handles the HTTP request to check if a cluster needs a rolling restart.
// @Summary Check if a cluster needs a rolling restart
// @Description Checks if a specified cluster needs a rolling restart.
// @Tags Database
// @Produce text/plain
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "200 -Need rolling restart!"
// @Failure 500 {string} string "503 -No rolling restart needed!" or "500 -No cluster"
// @Router /api/clusters/{clusterName}/need-rolling-restart [get]
func (repman *ReplicationManager) handlerMuxServerNeedRollingRestart(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {

		if mycluster.HasRequestDBRollingRestart() {
			w.Write([]byte("200 -Need rolling restart!"))
			return
		}
		w.Write([]byte("503 -No rooling reprov restart!"))
		http.Error(w, "Encoding error", http.StatusServiceUnavailable)

	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServersPortIsMasterStatus handles the HTTP request to check if a server port is a master within a cluster.
// @Summary Check if a server port is a master
// @Description Checks if a specified server port within a cluster is a master.
// @Tags Database
// @Produce text/plain
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string true "Server Port"
// @Success 200 {string} string "200 -Valid Master!"
// @Failure 500 {string} string "No cluster"
// @Failure 503 {string} string "503 -Not a Valid Master!"
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/is-master [get]
func (repman *ReplicationManager) handlerMuxServersPortIsMasterStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		node := mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		if node == nil {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("503 -Node not Found!"))
			return
		}
		if node != nil && mycluster.IsActive() && !mycluster.IsInFailover() && node.IsValidMasterCheck() {
			w.Write([]byte("200 -Valid Master!"))
			return

		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("503 -Not a Valid Master!"))
			return
		}
	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServersIsSlaveStatus handles the HTTP request to check if a server is a slave within a cluster.
// @Summary Check if a server is a slave
// @Description Checks if a specified server within a cluster is a slave.
// @Tags Database
// @Produce text/plain
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "200 -Valid Slave!"
// @Failure 500 {string} string "No cluster"
// @Failure 503 {string} string "503 -Not a Valid Slave!"
// @Router /api/clusters/{clusterName}/servers/{serverName}/is-slave [get]
func (repman *ReplicationManager) handlerMuxServersIsSlaveStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil && mycluster.IsActive() && node.IsValidSlaveCheck() {
			w.Write([]byte("200 -Valid Slave!"))
			return
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("503 -Not a Valid Slave!"))
		}

	} else {

		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServersPortIsSlaveStatus handles the HTTP request to check if a server port is a slave within a cluster.
// @Summary Check if a server port is a slave
// @Description Checks if a specified server port within a cluster is a slave.
// @Tags Database
// @Produce text/plain
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string true "Server Port"
// @Success 200 {string} string "200 -Valid Slave!"
// @Failure 500 {string} string "No cluster"
// @Failure 503 {string} string "503 -Not a Valid Slave!"
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/is-slave [get]
func (repman *ReplicationManager) handlerMuxServersPortIsSlaveStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		node := mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		if node != nil && mycluster.IsActive() && node.IsValidSlaveCheck() {
			w.Write([]byte("200 -Valid Slave!"))
			return
		} else {
			http.Error(w, "-Not a Valid Slave!", http.StatusServiceUnavailable)
			return
		}

	} else {

		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServersPortIsReaderStatus is bug #6's fix (see
// HAPROXY_LIVE_K8S_TEST_REPORT.md), added as a NEW route deliberately
// instead of changing handlerMuxServersPortIsSlaveStatus in place: that
// handler backs two routes ("/api/.../is-slave" and the unprefixed
// "/clusters/.../slave-status") that HAProxy's external-check command polls
// continuously in every already-deployed haproxy-mode=externalcheck cluster.
// Changing its behavior would silently flip live read-backend membership for
// any existing deployment that already has proxy-servers-read-on-master-
// no-slave set (even if that flag has always been a no-op for them until
// now) the moment the binary is upgraded -- a live, continuously-polled
// health-check contract is not the place for a surprise behavior change.
// This route is new, so nothing depends on its old behavior; only a proxy
// that is (re)provisioned after this fix gets a checkslave script pointed at
// it (see the moduleset's proxy_cnf_checkslave and
// localhostCheckScriptContent), making the fix opt-in via reprovisioning
// rather than an instant flip for already-running proxies. See
// IsValidReaderCheck for how this differs from IsValidSlaveCheck.
func (repman *ReplicationManager) handlerMuxServersPortIsReaderStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "No cluster", 500)
		return
	}
	node := mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
	if node != nil && mycluster.IsActive() && node.IsValidReaderCheck() {
		w.Write([]byte("200 -Valid Read Target!"))
		return
	}
	http.Error(w, "-Not a Valid Read Target!", http.StatusServiceUnavailable)
}

// handlerMuxServersPortBackup handles the HTTP request to perform a physical backup on a specific server port within a cluster.
// @Summary Perform a physical backup on a server port
// @Description Initiates a physical backup on a specified server port within a cluster.
// @Tags DatabaseBackup
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string true "Server Port"
// @Success 200 {string} string "Backup initiated successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/backup [get]
func (repman *ReplicationManager) handlerMuxServersPortBackup(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		if !node.IsDown() && !node.IsMaintenance {
			go node.JobBackupPhysical()
			return
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(fmt.Sprintf("503 -Not a Valid Slave! Cluster IsActive=%t IsDown=%t IsMaintenance=%t HasReplicationIssue=%t ", mycluster.IsActive(), node.IsDown(), node.IsMaintenance, node.HasReplicationIssue())))
		}
	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServersPortConfig handles the HTTP request to get the configuration of a specific server port within a cluster
// @Summary Get server port configuration
// @Description Retrieves the configuration of a specified server port within a cluster.
// @Tags Database
// @Produce application/octet-stream
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string true "Server Port"
// @Param dummy path string false "Dummy Config"
// @Success 200 {file} file "Configuration file"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "File not found"
// @Failure 500 {string} string "No cluster" or "No server"
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/config [get]
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/config/{dummy} [get]
func (repman *ReplicationManager) handlerMuxServersPortConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)

	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if mycluster.Conf.APISecureConfig {
			valid, _ := repman.IsValidClusterACL(r, mycluster)
			if !valid && r.Method == http.MethodGet && repman.jobsTokenForServer(r, mycluster) {
				// the init container's fetch with the jobs login (replication-manager-cli job
				// config): a jobs token of this very server reads its config archive, and only
				// that (no rule: the /config rule would also open config-gen and
				// config-path-preserve to it, JOB_LOGIN.md)
				valid = true
			}
			if !valid {
				// Orchestrator-driven bootstrap (e.g. the K8s init-container
				// wget in cluster/prov_k8s_db.go) has no JWT to send, only
				// the HTTP Basic Auth it sends as an Authorization header.
				if u, p, ok := r.BasicAuth(); ok {
					valid = mycluster.IsValidACL(u, p, r.URL.Path, cluster.AuthMethodSubmittedPassword)
				}
			}
			if !valid {
				http.Error(w, "No valid ACL", http.StatusForbidden)
				return
			}
		}

		node := mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		proxy := mycluster.GetProxyFromURL(vars["serverName"] + ":" + vars["serverPort"])
		if node != nil {
			if node.IsIgnored() {
				http.Error(w, "Server is ignored, skipping config regeneration", 500)
				return
			}

			if vars["dummy"] == "dummy" {
				node.GetDummyConfig()
			} else {
				node.GetDatabaseConfig()
			}
			data, err := os.ReadFile(string(node.Datadir + "/config.tar.gz"))
			if err != nil {
				r.URL.Path = r.URL.Path + ".tar.gz"
				w.WriteHeader(404)
				w.Write([]byte("404 Something went wrong reading : " + string(node.Datadir+"/config.tar.gz") + " " + err.Error() + " - " + http.StatusText(404)))
				return
			}
			w.Write(data)

		} else if proxy != nil {
			proxy.GetProxyConfig()
			data, err := os.ReadFile(string(proxy.GetDatadir() + "/config.tar.gz"))
			if err != nil {
				r.URL.Path = r.URL.Path + ".tar.gz"
				w.WriteHeader(404)
				w.Write([]byte("404 Something went wrong reading : " + string(proxy.GetDatadir()+"/config.tar.gz") + " " + err.Error() + " - " + http.StatusText(404)))

				return
			}
			w.Write(data)
		} else {
			http.Error(w, "No server", 500)
		}
	} else {
		http.Error(w, "No cluster", 500)
	}
}

// handlerMuxServersPortRegenerateConfig handles the HTTP request to regenerate the configuration of a specific server port within a cluster.
// @Summary Get server port configuration
// @Description Retrieves the configuration of a specified server port within a cluster.
// @Tags Database
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string true "Server Port"
// @Success 200 {string} string "Configuration regenerated successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster" or "No server"
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/config-gen [get]
func (repman *ReplicationManager) handlerMuxServersPortRegenerateConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if mycluster.Conf.APISecureConfig {
			if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
				http.Error(w, "No valid ACL", http.StatusForbidden)
				return
			}
		}
		node := mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		proxy := mycluster.GetProxyFromURL(vars["serverName"] + ":" + vars["serverPort"])
		if node != nil {
			if node.IsIgnored() {
				http.Error(w, "Server is ignored, skipping config regeneration", 500)
				return
			}

			go func() {
				defer mycluster.LogPanicToFile("printdefault")

				err := node.GetDatabaseConfig()
				if err != nil {
					mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error regenerating config for %s:%s: %s", vars["serverName"], vars["serverPort"], err.Error())
				}

				node.SetConfigRefreshCookie()
			}()
		} else if proxy != nil {
			proxy.GetProxyConfig() // Regenerate the config
		} else {
			http.Error(w, "No server", 500)
		}
	} else {
		http.Error(w, "No cluster", 500)
	}
}

type DecodedData struct {
	Data string `json:"data"`
	IV   string `json:"iv,omitempty"`  // a job body's random IV (one-time format, cluster.OpenJobBody)
	Key  string `json:"key,omitempty"` // a job body's key: "jobs" (the cluster's jobs key) or "db" (the server's password)
}

// handlerMuxServersWriteLog handles the HTTP request to write logs for a specific server within a cluster.
// @Summary Write logs for a server
// @Description Writes logs for a specified server within a cluster.
// @Tags DatabaseTasks
// @Produce json
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string true "Server Port"
// @Param task path string true "Task"
// @Param data body DecodedData true "Log Data"
// @Success 200 {object} ApiResponse "Message logged"
// @Failure 400 {string} string "Bad request: Task is not registered" or "Decode reading body" or "Decode body"
// @Failure 500 {string} string "No cluster" or "No server" or "Error decrypting data"
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/write-log/{task} [post]
func (repman *ReplicationManager) handlerMuxServersWriteLog(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		var mod int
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
		case "mariabackup", "xtrabackup", "mysqldump", "reseedxtrabackup", "reseedmariabackup", "flashbackxtrabackup", "flashbackmariadbackup", "reseedmysqldump", "flashbackmysqldump":
			mod = config.ConstLogModBackupStream
		case "zfssnapback", "stop", "restart", "start", "main", "jobs-check", "jobs-upgrade", "print-defaults", "cpimport", "ariapack":
			mod = config.ConstLogModTask
		default:
			http.Error(w, "Bad request: Task is not registered", http.StatusBadRequest)
			return
		}

		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, fmt.Sprintf("Decode reading body :%s", err.Error()), http.StatusBadRequest)
			return
		}

		node := mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		if node != nil {
			// a job body: one-time only (a legacy one may only fetch the new script)
			decrypted, _, code, err := node.OpenJobBody(body, time.Now(), false)
			if err != nil {
				node.SetErrState("WARN0158", "WARNING", "JOB", config.ClusterError["WARN0158"], node.URL, err.Error())
				http.Error(w, err.Error(), code)
				return
			}

			if err := node.ParseDecryptedLogs(decrypted, mod, task); err != nil {
				node.SetErrState("WARN0158", "WARNING", "JOB", config.ClusterError["WARN0158"], node.URL, err.Error())
				http.Error(w, "Error parsing decrypted data : "+err.Error(), http.StatusInternalServerError)
				return
			}

			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(ApiResponse{Data: "Message logged", Success: true})

		} else {
			http.Error(w, "No server", 500)
		}
	} else {
		http.Error(w, "No cluster", 500)
	}
}

// handlerMuxServerProcesslist handles the HTTP request to get the process list of a specific server within a cluster.
// @Summary Get process list of a server
// @Description Retrieves the process list of a specified server within a cluster.
// @Tags Database
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {object} map[string]interface{} "Process list retrieved successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Encoding error"
// @Router /api/clusters/{clusterName}/servers/{serverName}/processlist [get]
func (repman *ReplicationManager) handlerMuxServerProcesslist(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil && !node.IsDown() {
			e := json.NewEncoder(w)
			e.SetIndent("", "\t")
			prl := node.GetProcessList()
			err := e.Encode(prl)
			if err != nil {
				http.Error(w, "Encoding error", 500)
				return
			}
			return
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("503 -Not a Valid Server!"))
		}

	} else {

		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServerMetaDataLocks handles the HTTP request to get metadata locks of a specific server within a cluster.
// @Summary Get metadata locks of a server
// @Description Retrieves the metadata locks of a specified server within a cluster.
// @Tags Database
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {object} map[string]interface{} "Metadata locks retrieved successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Encoding error"
// @Router /api/clusters/{clusterName}/servers/{serverName}/meta-data-locks [get]
func (repman *ReplicationManager) handlerMuxServerMetaDataLocks(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil && !node.IsDown() {
			e := json.NewEncoder(w)
			e.SetIndent("", "\t")
			prl := node.GetMetaDataLocks()
			err := e.Encode(prl)
			if err != nil {
				http.Error(w, "Encoding error", 500)
				return
			}
			return
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("503 -Not a Valid Server!"))
		}
	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServerQueryResponseTime handles the HTTP request to get query response time of a specific server within a cluster.
// @Summary Get query response time of a server
// @Description Retrieves the query response time of a specified server within a cluster.
// @Tags DatabaseQueries
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {object} map[string]interface{} "Query response time retrieved successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Encoding error"
// @Router /api/clusters/{clusterName}/servers/{serverName}/query-response-time [get]
func (repman *ReplicationManager) handlerMuxServerQueryResponseTime(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil && !node.IsDown() {
			e := json.NewEncoder(w)
			e.SetIndent("", "\t")
			prl := node.GetQueryResponseTime()
			err := e.Encode(prl)
			if err != nil {
				http.Error(w, "Encoding error", 500)
				return
			}
			return
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("503 -Not a Valid Server!"))
		}
	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServerErrorLog handles the HTTP request to get the error log of a specific server within a cluster.
// @Summary Get error log of a server
// @Description Retrieves the error log of a specified server within a cluster.
// @Tags DatabaseLogs
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {object} map[string]interface{} "Error log retrieved successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Encoding error"
// @Router /api/clusters/{clusterName}/servers/{serverName}/errorlog [get]
func (repman *ReplicationManager) handlerMuxServerErrorLog(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			e := json.NewEncoder(w)
			e.SetIndent("", "\t")
			l := node.GetErrorLog()
			err := e.Encode(l.Buffer)
			if err != nil {
				http.Error(w, "Encoding error", 500)
				return
			}
			return
		} else {
			http.Error(w, "Server not found", 500)
		}
	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxSqlErrorLog handles the HTTP request to get the SQL error log of a specific server within a cluster.
// @Summary Get SQL error log of a server
// @Description Retrieves the SQL error log of a specified server within a cluster.
// @Tags DatabaseLogs
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {object} map[string]interface{} "SQL error log retrieved successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Encoding error"
// @Router /api/clusters/{clusterName}/servers/{serverName}/sqlerrorlog [get]
func (repman *ReplicationManager) handlerMuxServerSqlErrorLog(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			e := json.NewEncoder(w)
			e.SetIndent("", "\t")
			l := node.GetSqlErrorLog()
			err := e.Encode(l.Buffer)
			if err != nil {
				http.Error(w, "Encoding error", 500)
				return
			}
			return
		} else {
			http.Error(w, "Server not found", 500)
		}
	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServerAuditLog handles the HTTP request to get the audit log of a specific server within a cluster.
// @Summary Get audit log of a server
// @Description Retrieves the audit log of a specified server within a cluster.
// @Tags DatabaseLogs
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {object} map[string]interface{} "Audit log retrieved successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Encoding error"
// @Router /api/clusters/{clusterName}/servers/{serverName}/auditlog [get]
func (repman *ReplicationManager) handlerMuxServerAuditLog(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			e := json.NewEncoder(w)
			e.SetIndent("", "\t")
			l := node.GetAuditLog()
			err := e.Encode(l.Buffer)
			if err != nil {
				http.Error(w, "Encoding error", 500)
				return
			}
			return
		} else {
			http.Error(w, "Server not found", 500)
		}
	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServerSlowLog handles the HTTP request to get the slow log of a specific server within a cluster.
// @Summary Get slow log of a server
// @Description Retrieves the slow log of a specified server within a cluster.
// @Tags DatabaseQueries
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {object} map[string]interface{} "Slow log retrieved successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Encoding error"
// @Router /api/clusters/{clusterName}/servers/{serverName}/slow-queries [get]
func (repman *ReplicationManager) handlerMuxServerSlowLog(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			e := json.NewEncoder(w)
			e.SetIndent("", "\t")
			l := node.GetSlowLog()
			err := e.Encode(l)
			if err != nil {
				http.Error(w, "Encoding error", 500)
				return
			}
			return
		} else {
			http.Error(w, "Server not found", 500)
		}

	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServerPFSStatements handles the HTTP request to get PFS statements of a specific server within a cluster.
// @Summary Get PFS statements of a server
// @Description Retrieves the PFS statements of a specified server within a cluster.
// @Tags DatabaseQueries
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {object} map[string]interface{} "PFS statements retrieved successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Encoding error"
// @Router /api/clusters/{clusterName}/servers/{serverName}/digest-statements-pfs [get]
func (repman *ReplicationManager) handlerMuxServerPFSStatements(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil && !node.IsDown() {
			e := json.NewEncoder(w)
			e.SetIndent("", "\t")
			l := node.GetPFSStatements()
			err := e.Encode(l)
			if err != nil {
				http.Error(w, "Encoding error", 500)
				return
			}
			return
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("503 -Not a Valid Server!"))
		}
	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServerPFSStatementsSlowLog handles the HTTP request to get PFS statements from the slow log of a specific server within a cluster.
// @Summary Get PFS statements from the slow log of a server
// @Description Retrieves the PFS statements from the slow log of a specified server within a cluster.
// @Tags DatabaseQueries
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {object} map[string]interface{} "PFS statements from slow log retrieved successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Encoding error"
// @Router /api/clusters/{clusterName}/servers/{serverName}/digest-statements-slow [get]
func (repman *ReplicationManager) handlerMuxServerPFSStatementsSlowLog(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil && !node.IsDown() {
			e := json.NewEncoder(w)
			e.SetIndent("", "\t")
			l := node.GetPFSStatementsSlowLog()
			err := e.Encode(l)
			if err != nil {
				http.Error(w, "Encoding error", 500)
				return
			}
			return
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("503 -Not a Valid Server!"))
		}

	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServerVariables handles the HTTP request to get the variables of a specific server within a cluster.
// @Summary Get variables of a server
// @Description Retrieves the variables of a specified server within a cluster.
// @Tags Database
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param diff query string false "Show differences (true/false)" default(false)
// @Success 200 {object} map[string]interface{} "Variables retrieved successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Encoding error"
// @Router /api/clusters/{clusterName}/servers/{serverName}/variables [get]
func (repman *ReplicationManager) handlerMuxServerVariables(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			// Read diff from query parameter instead of path parameter
			diff := r.URL.Query().Get("diff") == "true"
			e := json.NewEncoder(w)
			e.SetIndent("", "\t")
			l := node.GetVariables(diff)
			err := e.Encode(l)
			if err != nil {
				http.Error(w, "Encoding error", 500)
				return
			}
			return
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("503 -Not a Valid Server!"))
		}

	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServerStatus handles the HTTP request to get the status of a specific server within a cluster.
// @Summary Get status of a server
// @Description Retrieves the status of a specified server within a cluster.
// @Tags Database
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {object} map[string]interface{} "Status retrieved successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Encoding error"
// @Router /api/clusters/{clusterName}/servers/{serverName}/status [get]
func (repman *ReplicationManager) handlerMuxServerStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil && !node.IsDown() {
			e := json.NewEncoder(w)
			e.SetIndent("", "\t")
			l := node.GetStatus()
			err := e.Encode(l)
			if err != nil {
				http.Error(w, "Encoding error", 500)
				return
			}
			return
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("503 -Not a Valid Server!"))
		}

	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServerStatusDelta handles the HTTP request to get the status delta of a specific server within a cluster.
// @Summary Get status delta of a server
// @Description Retrieves the status delta of a specified server within a cluster.
// @Tags Database
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {object} map[string]interface{} "Status delta retrieved successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Encoding error"
// @Router /api/clusters/{clusterName}/servers/{serverName}/status-delta [get]
func (repman *ReplicationManager) handlerMuxServerStatusDelta(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil && !node.IsDown() {
			e := json.NewEncoder(w)
			e.SetIndent("", "\t")
			l := node.GetStatusDelta()
			err := e.Encode(l)
			if err != nil {
				http.Error(w, "Encoding error", 500)
				return
			}
			return
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("503 -Not a Valid Server!"))
		}

	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServerTables handles the HTTP request to get the tables of a specific server within a cluster.
// @Summary Get tables of a server
// @Description Retrieves the tables of a specified server within a cluster.
// @Tags Database
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {object} map[string]interface{} "Tables retrieved successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Encoding error"
// @Router /api/clusters/{clusterName}/servers/{serverName}/tables [get]
func (repman *ReplicationManager) handlerMuxServerTables(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil && !node.IsDown() {
			e := json.NewEncoder(w)
			e.SetIndent("", "\t")
			l := node.GetTables()
			err := e.Encode(l)
			if err != nil {
				http.Error(w, "Encoding error", 500)
				return
			}
			return
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("503 -Not a Valid Server!"))
		}

	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServerVTables handles the HTTP request to get the virtual tables of a specific server within a cluster.
// @Summary Get virtual tables of a server
// @Description Retrieves the virtual tables of a specified server within a cluster.
// @Tags Database
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {object} map[string]interface{} "Virtual tables retrieved successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Encoding error"
// @Router /api/clusters/{clusterName}/servers/{serverName}/vtables [get]
func (repman *ReplicationManager) handlerMuxServerVTables(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil && !node.IsDown() {
			e := json.NewEncoder(w)
			e.SetIndent("", "\t")
			l := node.GetVTables()
			err := e.Encode(l)
			if err != nil {
				http.Error(w, "Encoding error", 500)
				return
			}
			return
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("503 -Not a Valid Server!"))
		}

	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxRunJobs handles the HTTP request to run jobs on a specific server within a cluster.
// @Summary Run jobs on a server
// @Description Runs jobs on a specified server within a cluster.
// @Tags DatabaseTasks
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Run jobs command issued"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/run-jobs [get]
func (repman *ReplicationManager) handlerMuxRunJobs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			node.SetWaitRunJobSSHCookie()
			w.Write([]byte("Run jobs command issued"))
			return
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("503 -Not a Valid Server!"))
		}
	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServerSchemas handles the HTTP request to get the schemas of a specific server within a cluster.
// @Summary Get schemas of a server
// @Description Retrieves the schemas of a specified server within a cluster.
// @Tags DatabaseSchema
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {object} map[string]interface{} "Schemas retrieved successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Encoding error"
// @Router /api/clusters/{clusterName}/servers/{serverName}/schemas [get]
func (repman *ReplicationManager) handlerMuxServerSchemas(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil && !node.IsDown() {
			e := json.NewEncoder(w)
			e.SetIndent("", "\t")
			l, _, _ := node.GetSchemas()
			err := e.Encode(l)
			if err != nil {
				http.Error(w, "Encoding error", 500)
				return
			}
			return
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("503 -Not a Valid Server!"))
		}

	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServerInnoDBStatus handles the HTTP request to get the InnoDB status of a specific server within a cluster.
// @Summary Get InnoDB status of a server
// @Description Retrieves the InnoDB status of a specified server within a cluster.
// @Tags Database
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {object} map[string]interface{} "InnoDB status retrieved successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Encoding error"
// @Router /api/clusters/{clusterName}/servers/{serverName}/status-innodb [get]
func (repman *ReplicationManager) handlerMuxServerInnoDBStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil && !node.IsDown() {
			e := json.NewEncoder(w)
			e.SetIndent("", "\t")
			l := node.GetInnoDBStatus()
			err := e.Encode(l)
			if err != nil {
				http.Error(w, "Encoding error", 500)
				return
			}
			return
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("503 -Not a Valid Server!"))
		}

	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServerAllSlavesStatus handles the HTTP request to get the status of all slaves of a specific server within a cluster.
// @Summary Get status of all slaves of a server
// @Description Retrieves the status of all slaves of a specified server within a cluster.
// @Tags Database
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {object} map[string]interface{} "Status of all slaves retrieved successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Encoding error"
// @Router /api/clusters/{clusterName}/servers/{serverName}/all-slaves-status [get]
func (repman *ReplicationManager) handlerMuxServerAllSlavesStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil && !node.IsDown() {
			e := json.NewEncoder(w)
			e.SetIndent("", "\t")
			l := node.GetAllSlavesStatus()
			err := e.Encode(l)
			if err != nil {
				http.Error(w, "Encoding error", 500)
				return
			}
			return
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("503 -Not a Valid Server!"))
		}

	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxServerMasterStatus handles the HTTP request to get the master status of a specific server within a cluster.
// @Summary Get master status of a server
// @Description Retrieves the master status of a specified server within a cluster.
// @Tags Database
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {object} map[string]interface{} "Master status retrieved successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Encoding error"
// @Router /api/clusters/{clusterName}/servers/{serverName}/master-status [get]
func (repman *ReplicationManager) handlerMuxServerMasterStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil && !node.IsDown() {
			e := json.NewEncoder(w)
			e.SetIndent("", "\t")
			l := node.GetMasterStatus()
			err := e.Encode(l)
			if err != nil {
				http.Error(w, "Encoding error", 500)
				return
			}
			return
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("503 -Not a Valid Server!"))
		}

	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxSkipReplicationEvent handles the HTTP request to skip a replication event on a specific server within a cluster.
// @Summary Skip a replication event on a server
// @Description Skips a replication event on a specified server within a cluster.
// @Tags DatabaseReplication
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Replication event skipped successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/skip-replication-event [get]
func (repman *ReplicationManager) handlerMuxSkipReplicationEvent(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil && !node.IsDown() {
			node.SkipReplicationEvent(cluster.LinkByOperator)
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("503 -Not a Valid Server!"))
		}
	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxSetInnoDBMonitor handles the HTTP request to toggle InnoDB monitor on a specific server within a cluster.
// @Summary Toggle InnoDB monitor on a server
// @Description Toggles the InnoDB monitor on a specified server within a cluster.
// @Tags Database
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "InnoDB monitor toggled successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/toggle-innodb-monitor [get]
func (repman *ReplicationManager) handlerMuxSetInnoDBMonitor(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil && !node.IsDown() {
			node.SetInnoDBMonitor()
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("503 -Not a Valid Server!"))
		}
	} else {
		http.Error(w, "No cluster", 500)
		return
	}
}

// handlerMuxGetDatabaseServiceConfig handles the HTTP request to get the
// database service/manifest view of a specific server within a cluster --
// one route shared by every orchestrator that has such a view, keyed by a
// {orchestrator} path segment rather than one hardcoded route name per
// orchestrator (the route used to be literally "service-opensvc", which
// would have been misleading to also serve Kubernetes content under).
// OpenSVC returns the raw service config text it would push
// (GetDatabaseServiceConfig, prov_opensvc_db.go); Kubernetes has no
// equivalent single "service config" object, so it returns the live
// Deployment/Service/PVC/Pod manifests as JSON instead
// (K8SGetDatabaseManifests, #1497 gap 6) -- Content-Type is set
// accordingly so the caller can tell which shape it got. The path segment
// must match the cluster's actual configured orchestrator (repman's own
// config is always authoritative over what a caller requests) -- a
// mismatch is a 400, not a silent fall-through to whichever branch the
// caller asked for.
// @Summary Get database service/manifest view of a server
// @Description Retrieves the database service configuration or live manifests of a specified server within a cluster: raw OpenSVC service config text, or live Kubernetes manifests as JSON.
// @Tags Database
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param orchestrator path string true "Orchestrator (must match the cluster's configured orchestrator)"
// @Success 200 {string} string "Database service configuration retrieved successfully"
// @Failure 400 {string} string "Orchestrator does not match cluster configuration"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/service/{orchestrator} [get]
func (repman *ReplicationManager) handlerMuxGetDatabaseServiceConfig(w http.ResponseWriter, r *http.Request) {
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
	status, contentType, body := buildDatabaseServiceConfigResponse(mycluster, vars["serverName"], vars["orchestrator"])
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.WriteHeader(status)
	w.Write(body)
}

// buildDatabaseServiceConfigResponse is handlerMuxGetDatabaseServiceConfig's
// orchestrator switch, factored out so it's directly testable without a
// real JWT (IsValidClusterACL requires one, with no bypass -- matching
// buildS3ProviderReferencesResponse's "business logic separate from the
// ACL-gated handler" pattern, api_cluster.go).
func buildDatabaseServiceConfigResponse(mycluster *cluster.Cluster, serverName, orchestrator string) (status int, contentType string, body []byte) {
	if orchestrator != mycluster.GetOrchestrator() {
		return http.StatusBadRequest, "", []byte("Orchestrator does not match cluster configuration")
	}
	switch mycluster.GetOrchestrator() {
	case config.ConstOrchestratorKubernetes:
		node := mycluster.GetServerFromName(serverName)
		if node == nil {
			return http.StatusInternalServerError, "", []byte("503 -Not a Valid Server!")
		}
		b, _ := json.Marshal(mycluster.K8SGetDatabaseManifests(node))
		return http.StatusOK, "application/json", b
	case config.ConstOrchestratorOpenSVC:
		node := mycluster.GetServerFromName(serverName)
		if node == nil {
			return http.StatusInternalServerError, "", []byte("503 -Not a Valid Server!")
		}
		return http.StatusOK, "", mycluster.GetDatabaseServiceConfig(node)
	default:
		return http.StatusOK, "", []byte("")
	}
}

// handlerMuxServerTaskCancel handles the HTTP request to cancel a task on a specific server within a cluster.
// @Summary Cancel a task on a server
// @Description Cancels a task identified by its name on a specified server within a cluster.
// @Tags DatabaseTasks
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param task path string true "Task Name"
// @Success 200 {string} string "Task canceled successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Error canceling task"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/job-cancel/{task} [get]
func (repman *ReplicationManager) handlerMuxServerTaskCancel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			err := node.JobsCancelTasks(true, vars["task"])
			if err != nil {
				http.Error(w, fmt.Sprintf("Error canceling %s task: %s", vars["task"], err.Error()), 500)
			}
		} else {
			http.Error(w, "No server", 500)
		}
	} else {
		http.Error(w, "No cluster", 500)
	}
}

// handlerMuxServerConfig handles the HTTP request to get the configuration of a specific server port within a cluster
// @Summary Get server port configuration
// @Description Retrieves the configuration of a specified server port within a cluster.
// @Tags Database
// @Produce application/octet-stream
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param dummy path string false "Config is a dummy file"
// @Success 200 {file} file "Configuration file"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "File not found"
// @Failure 500 {string} string "No cluster" or "No server"
// @Router /api/clusters/{clusterName}/servers/{serverName}/config [get]
// @Router /api/clusters/{clusterName}/servers/{serverName}/config/{dummy} [get]
func (repman *ReplicationManager) handlerMuxServerConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)

	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if mycluster.Conf.APISecureConfig {
			if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
				http.Error(w, "No valid ACL", http.StatusForbidden)
				return
			}
		}

		node := mycluster.GetServerFromName(vars["serverName"])
		proxy := mycluster.GetProxyFromName(vars["serverName"])
		if node != nil {
			if vars["dummy"] == "dummy" {
				node.GetDummyConfig()
			} else {
				node.GetDatabaseConfig()
			}
			data, err := os.ReadFile(string(node.Datadir + "/config.tar.gz"))
			if err != nil {
				r.URL.Path = r.URL.Path + ".tar.gz"
				w.WriteHeader(404)
				w.Write([]byte("404 Something went wrong reading : " + string(node.Datadir+"/config.tar.gz") + " " + err.Error() + " - " + http.StatusText(404)))
				return
			}
			defer node.SetWaitJobsCheckCookie()
			w.Write(data)
		} else if proxy != nil {
			proxy.GetProxyConfig()
			data, err := os.ReadFile(string(proxy.GetDatadir() + "/config.tar.gz"))
			if err != nil {
				r.URL.Path = r.URL.Path + ".tar.gz"
				w.WriteHeader(404)
				w.Write([]byte("404 Something went wrong reading : " + string(proxy.GetDatadir()+"/config.tar.gz") + " " + err.Error() + " - " + http.StatusText(404)))

				return
			}
			w.Write(data)
		} else {
			http.Error(w, "No server", 500)
		}
	} else {
		http.Error(w, "No cluster", 500)
	}
}

// handlerMuxServersPortConfigReceiver handles the HTTP request to open receiver ports for configuration files on a specific server within a cluster. It will return the environment variables.
// @Summary Open receiver ports for configuration files on a server
// @Description Opens receiver ports for configuration files on a specified server within a cluster.
// @Tags Database
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server ID <dbxxx / pxxxx> (Without Port) / Server Host (With Port)"
// @Param serverPort path string false "Server Port"
// @Success 200 {string} string "export <environment variables>; export <environment variables>; ..."
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Error opening receiver ports"
// @Router /api/clusters/{clusterName}/servers/{serverName}/config-receiver [get]
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/config-receiver [get]
func (repman *ReplicationManager) handlerMuxServersPortConfigReceiver(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		defer mycluster.LogPanicToFile("printdefault")

		if mycluster.Conf.APISecureConfig {
			if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
				http.Error(w, "No valid ACL", http.StatusForbidden)
				return
			}
		}
		var node *cluster.ServerMonitor
		if vars["serverPort"] == "" {
			node = mycluster.GetServerFromName(vars["serverName"])
		} else {
			node = mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		}
		if node != nil {
			if node.IsIgnored() {
				http.Error(w, "Server is ignored", 500)
				return
			}
			node.DelConfigRefreshCookie()

			env, err := node.JobReceiveConfigFiles()
			if err != nil {
				http.Error(w, "Error while opening receiver ports", 500)
			}

			jsonData, err := json.Marshal(env)
			if err != nil {
				http.Error(w, "Encoding error", 500)
			}

			w.Header().Set("Content-Type", "application/json")
			w.Write(jsonData)
			return
		} else {
			http.Error(w, "No server", 500)
		}
	} else {
		http.Error(w, "No cluster", 500)
	}
}

// secretLoginHandler handles the HTTP request for secret login.
// @Summary Secret login
// @Description Handles secret login for a specified server within a cluster.
// @Tags Database
// @Produce json
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string false "Server Port"
// @Param data body DecodedData true "Encoded data"
// @Success 200 {string} string "Token"
// @Failure 400 {string} string "Decode reading body" or "Decode body"
// @Failure 401 {string} string "Invalid secret"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "No cluster" or "No server" or "Error decrypting data" or "Error signing token"
// @Router /api/clusters/{clusterName}/servers/{serverName}/secret-login [post]
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/secret-login [post]
// handlerMuxServerDBUConsumed receives the DBU sensor push from the DB container:
// the four raw per-axis period maxima (memory.current, cpu rate, io rate, statfs
// disk — all read cheaply at the system/cgroup level). repman does the DBU
// semantics (normalise, pivot, biggest-contributor) so no client DB CPU is spent
// on it, then stores the reading on the server for Graphite emission on the loop.
func (repman *ReplicationManager) handlerMuxServerDBUConsumed(w http.ResponseWriter, r *http.Request) {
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
	node := mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
	if node == nil {
		http.Error(w, "Server Not Found", 500)
		return
	}

	var req struct {
		WindowStart  time.Time `json:"windowStart"`
		WindowEnd    time.Time `json:"windowEnd"`
		MemMaxBytes  int64     `json:"memMaxBytes"`
		CpuMaxCores  float64   `json:"cpuMaxCores"`
		IoMaxIops    float64   `json:"ioMaxIops"`
		DiskMaxBytes int64     `json:"diskMaxBytes"`
		// the datadir file system's free space, what the binlog budget splits (#2142); absent
		// from an older jobs script
		DiskFreeBytes *int64 `json:"diskFreeBytes,omitempty"`
		// Internal network (cluster_net.go): cumulative octets of the database's own
		// interfaces, optional -- an older dbjobs_new.sh omits them.
		NetRxBytes *uint64 `json:"netRxBytes,omitempty"`
		NetTxBytes *uint64 `json:"netTxBytes,omitempty"`
		// cgroup wait counters (cpu.stat throttling, PSI totals): optional, a sensor
		// without them pushes the DBU maxima alone (srv_wait.go)
		Wait *cluster.WaitCounters `json:"wait,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Decode error: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.NetRxBytes != nil && req.NetTxBytes != nil {
		mycluster.IngestNetCounters(cluster.NetUnitDatabase, node.Name, req.WindowEnd, *req.NetRxBytes, *req.NetTxBytes)
	}
	if req.Wait != nil {
		node.IngestWaitCounters(req.WindowEnd, *req.Wait)
	}

	// The handler stays dumb: forward the raw maxima; the cluster's ResourceManager
	// owns the ratios, converts, and stores (survives reload). Returns the reading
	// for the debug log below.
	if req.DiskFreeBytes != nil && *req.DiskFreeBytes > 0 {
		node.SetDataDiskFree(*req.DiskFreeBytes, req.WindowEnd)
	}
	reading := node.IngestDBUMaxes(req.WindowStart, req.WindowEnd, req.MemMaxBytes, req.CpuMaxCores, req.IoMaxIops, req.DiskMaxBytes)

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg,
		"DBU consumed %s: %.2f (%s-bound) [cpu=%.2f mem=%.2f io=%.2f disk=%.2f]",
		node.URL, reading.Dbu, reading.Binding, reading.DbuCpu, reading.DbuMem, reading.DbuIo, reading.DbuDisk)

	w.WriteHeader(http.StatusOK)
}

// handlerMuxAppAPUConsumed receives the APU compute-sensor push for one stateless
// Compute unit (an app deployment or a proxy): the sensor in the service's jobs
// sidecar POSTs the raw per-axis period maxima, repman projects them to APU here
// (Compute profile) and records them as consumed, so the per-cluster APU graph and
// AppConsumedByCluster reflect live app/proxy compute. The DB CPU is never spent on it.
// @Summary Ingest an app/proxy APU compute-sensor push
// @Description The compute sensor (app/proxy jobs sidecar) POSTs raw cgroup period maxima (mem/cpu/disk) for one Compute unit; repman projects them to APU via the Compute profile and records them as consumed. kind = app | proxy. Optional netRxBytes/netTxBytes (cumulative octets of the pod interface) feed the internal network series net.<cluster>.<kind>.<name>.*.
// @Tags ClusterResources
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param kind path string true "Compute kind: app or proxy"
// @Param name path string true "App deployment or proxy name"
// @Success 200 {string} string "ingested"
// @Failure 403 {string} string "No valid ACL"
// @Failure 400 {string} string "Decode error / invalid kind"
// @Failure 404 {string} string "Cluster not found"
// @Router /api/clusters/{clusterName}/apu/{kind}/{name} [post]
func (repman *ReplicationManager) handlerMuxAppAPUConsumed(w http.ResponseWriter, r *http.Request) {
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
	kind := cluster.ComputeKind(vars["kind"])
	if kind != cluster.KindApp && kind != cluster.KindProxy {
		http.Error(w, "Invalid kind (app|proxy)", http.StatusBadRequest)
		return
	}
	var req struct {
		WindowStart  time.Time `json:"windowStart"`
		WindowEnd    time.Time `json:"windowEnd"`
		MemMaxBytes  int64     `json:"memMaxBytes"`
		CpuMaxCores  float64   `json:"cpuMaxCores"`
		DiskMaxBytes int64     `json:"diskMaxBytes"`
		// Internal network (cluster_net.go): cumulative octets of the pod's eth0, optional.
		NetRxBytes *uint64 `json:"netRxBytes,omitempty"`
		NetTxBytes *uint64 `json:"netTxBytes,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Decode error: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.NetRxBytes != nil && req.NetTxBytes != nil {
		netKind := cluster.NetUnitApp
		if kind == cluster.KindProxy {
			netKind = cluster.NetUnitProxy
		}
		mycluster.IngestNetCounters(netKind, vars["name"], req.WindowEnd, *req.NetRxBytes, *req.NetTxBytes)
	}
	reading := mycluster.IngestAppConsumedAPU(kind, vars["name"], req.WindowStart, req.WindowEnd, req.MemMaxBytes, req.CpuMaxCores, req.DiskMaxBytes)
	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg,
		"APU consumed %s/%s: %.2f (%s-bound) [cpu=%.2f mem=%.2f disk=%.2f]",
		kind, vars["name"], reading.Apu, reading.Binding, reading.ApuCpu, reading.ApuMem, reading.ApuDisk)
	w.WriteHeader(http.StatusOK)
}

func (repman *ReplicationManager) secretLoginHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)

	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "No cluster", 500)
		return
	}

	node, _, errcode, err := mycluster.SecretLoginCheck(vars, r.Body)
	if err != nil {
		http.Error(w, err.Error(), errcode)
		return
	}

	user, ok := mycluster.GetAPIUsers()["system"]
	if !ok {
		newpasswd, err := mycluster.GeneratePassword()
		if err != nil {
			newpasswd, err = mycluster.GeneratePassword()
			if err != nil {
				http.Error(w, "Error generating password: "+err.Error(), http.StatusInternalServerError)
				return
			}
		}

		uform := cluster.UserForm{
			Username: "system",
			Grants:   cluster.SystemServiceGrants(),
			Password: newpasswd,
		}

		mycluster.AddUser(uform, "admin", true)
		user = mycluster.GetAPIUsers()["system"]
	}

	// The token names the cluster's jobs principal, not `system`: the jobs grants only, on this
	// cluster (cluster.EnsureJobsPrincipal), for the server whose job body logged in (Server,
	// cluster.JobsTokenServerInScope), and no password. A one-time job body only reaches here
	// (SecretLoginCheck refuses a legacy one): a short token, the jobs script logs in again
	// before it expires.
	mycluster.EnsureJobsPrincipal()
	userInfo := struct {
		Name     string
		Role     string
		Password string
		Server   string
		Cluster  string // a jobs token acts on its own cluster only (jobsTokenClusterOK)
	}{mycluster.JobsPrincipalName(), "Member", "", node.URL, mycluster.Name}
	tokenString, err := repman.issueJWTFor(userInfo, "", repman.secretLoginTokenLifetime())
	if err != nil {
		http.Error(w, "Error signing token: "+err.Error(), http.StatusInternalServerError)
		return
	}

	if repman.Conf.MonitoringLogAPILogin && !repman.isAPILoginSilenced(user.User) {
		repman.logSecurityEvent("api_secret_login_success", user.User, r.RemoteAddr, "API secret login successful (dbjobs/service account)")
	}

	//create a token instance using the token string
	specs := r.Header.Get("Accept")
	//resp := token{tokenString}

	resp := AuthToken{
		Token: tokenString,
	}

	if strings.Contains(specs, "text/html") {
		w.Write([]byte(tokenString))
		return
	}

	repman.jsonResponse(resp, w)
}

// handlerMuxServersPortConfigPathPreserve handles the HTTP request to preserve or remove the configuration path for a specific server within a cluster.
// @Summary Preserve or remove configuration path for a server
// @Description Preserves or removes the configuration path for a specified server within a cluster.
// @Tags Database
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string false "Server Port"
// @Param preserve path string true "Preserve or remove configuration path (true/false)"
// @Success 200 {string} string "Configuration path preserved or removed successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Invalid value for preserve parameter"
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/config-path-preserve/{preserve} [get]
func (repman *ReplicationManager) handlerMuxServersPortConfigPathPreserve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		defer mycluster.LogPanicToFile("printdefault")

		if mycluster.Conf.APISecureConfig {
			if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
				http.Error(w, "No valid ACL", http.StatusForbidden)
				return
			}
		}
		node := mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		if node != nil {
			if strings.ToUpper(vars["preserve"]) == "TRUE" {
				node.PreserveConfigPath()
			} else if strings.ToUpper(vars["preserve"]) == "FALSE" {
				node.RemovePreservedConfigPath()
			} else {
				http.Error(w, "Invalid value for preserve parameter", 400)
				return
			}
		} else {
			http.Error(w, "No server", 500)
		}
	} else {
		http.Error(w, "No cluster", 500)
	}
}

// handlerMuxServersConfigPathPreserve handles the HTTP request to preserve or remove the configuration path for a specific server within a cluster.
// @Summary Preserve or remove configuration path for a server
// @Description Preserves or removes the configuration path for a specified server within a cluster.
// @Tags Database
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string false "Server Port"
// @Param preserve path string true "Preserve or remove configuration path (true/false)"
// @Success 200 {string} string "Configuration path preserved or removed successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Invalid value for preserve parameter"
// @Router /api/clusters/{clusterName}/servers/{serverName}/config-path-preserve/{preserve} [get]
func (repman *ReplicationManager) handlerMuxServersConfigPathPreserve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		defer mycluster.LogPanicToFile("printdefault")

		if mycluster.Conf.APISecureConfig {
			if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
				http.Error(w, "No valid ACL", http.StatusForbidden)
				return
			}
		}

		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			if strings.ToUpper(vars["preserve"]) == "TRUE" {
				node.PreserveConfigPath()
			} else if strings.ToUpper(vars["preserve"]) == "FALSE" {
				node.RemovePreservedConfigPath()
			} else {
				http.Error(w, "Invalid value for preserve parameter", 400)
				return
			}
		} else {
			http.Error(w, "No server", 500)
		}
	} else {
		http.Error(w, "No cluster", 500)
	}
}

// handlerMuxServerGetJobEntries handles the HTTP request to get job entries for a specific server within a cluster.
// @Summary Get job entries for a server
// @Description Retrieves the job entries for a specified server within a cluster.
// @Tags DatabaseTasks
// @Produce json
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string true "Server Port"
// @Success 200 {object} config.ServerTaskList "Job entries retrieved successfully"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/jobs [get]
func (repman *ReplicationManager) handlerMuxServerGetJobEntries(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(node.JobsGetEntries())
			return
		} else {
			http.Error(w, "No Server", http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", http.StatusInternalServerError)
		return
	}
}

// handlerMuxServerIsInTask checks if a server is in a specific task
// @Summary Check if a server is in a specific task
// @Description Checks if a specified server within a cluster is currently involved in a specific task.
// @Tags DatabaseTasks
// @Produce json
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string true "Server Port"
// @Param type path config.TaskName true "taskname"
// @Success 200 {string} string "true" or "false"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Error checking task status"
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/is-in-task/{taskname} [get]
func (repman *ReplicationManager) handlerMuxServerIsInTask(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	taskname := vars["taskname"]
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		node := mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		if node != nil {
			if node.IsInTask(taskname) {
				w.WriteHeader(http.StatusOK)
				w.Write([]byte("true"))
			} else {
				w.WriteHeader(http.StatusInternalServerError)
				w.Write([]byte("false"))
			}
			return
		} else {
			http.Error(w, "No Server", http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", http.StatusInternalServerError)
	}
}

// handlerMuxServerNeeds handles the HTTP request to check if a specific task needs to be performed on a server within a cluster.
// @Summary Check if a task needs to be performed on a server
// @Description Checks if a specified task needs to be performed on a server within a cluster.
// @Tags DatabaseTasks
// @Produce json
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string true "Server Port"
// @Param type path config.TaskName true "Type of check (e.g., 'config-refresh')"
// @Success 200 {string} string "true" or "false"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Error checking task necessity"
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/needs/{taskname} [get]
func (repman *ReplicationManager) handlerMuxServerNeeds(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	checktype := vars["taskname"]
	if mycluster != nil {
		node := mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		if node != nil && !node.IsDown() {
			// the CLI the jobs call with (none for an older script or CLI): the current
			// dbjobs_new.sh runs only with a CLI that names its version, which a script
			// upgrade does not bring; its upgrade then waits for the service restart
			if cli := jobapi.VersionFromUserAgent(r.UserAgent()); cli != "" {
				node.JobsCliCalled(cli)
			} else if checktype == string(config.ConstTaskJobsUpgrade) && !node.IsPostgreSQLHost() {
				node.DeferJobsUpgrade("")
				// 500 and "false" on purpose: it is how this route says "not needed", and what
				// every older script (check_task_needs) and CLI (job needs, exit 1) read as no
				w.WriteHeader(http.StatusInternalServerError)
				w.Write([]byte("false"))
				return
			}
			if ok, err := node.CheckTaskNeeded(checktype); err == nil {
				if ok {
					w.WriteHeader(http.StatusOK)
					w.Write([]byte("true"))
					return
				} else {
					w.WriteHeader(http.StatusInternalServerError)
					w.Write([]byte("false"))
					return
				}
			} else {
				w.WriteHeader(http.StatusInternalServerError)
				w.Write([]byte("500 -" + err.Error()))
				return
			}
		} else {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("500 -No valid server!"))
		}
	} else {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("500 -No cluster!"))
		return
	}
}

// handlerMuxServerJobsCheck handles the HTTP request to check jobs script on a specific server within a cluster.
// @Summary Check jobs on a server
// @Description Checks jobs on a specified server within a cluster by initiating a receiver for the current.jobs.tmp file.
// @Tags DatabaseTasks
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string false "Server Port"
// @Success 200 {string} string "SST_RECEIVER_PORT=<port>"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Error opening receiver ports"
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/actions/receive-jobs-check [get]
func (repman *ReplicationManager) handlerMuxServerJobsCheckReceiver(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		defer mycluster.LogPanicToFile("jobs-check")

		node, _, errcode, err := mycluster.SecretLoginCheckJobsUpgrade(vars, r.Body)
		if err != nil {
			http.Error(w, err.Error(), errcode)
			return
		}

		if node != nil {
			// the CLI the jobs run with (an older script without it names none)
			if cli := jobapi.VersionFromUserAgent(r.UserAgent()); cli != "" {
				node.JobsCliCalled(cli)
			}
			rcv_port, err := mycluster.SSTRunJobsCheckReceiver(node, filepath.Join(node.Datadir, "dbjobs_new.current"))
			if err != nil {
				http.Error(w, "Error opening receiver ports: "+err.Error(), 500)
				return
			}

			mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModSST, config.LvlInfo, "Jobs check receiver port %s opened for %s", rcv_port, node.Name)

			w.WriteHeader(200)
			w.Write([]byte("RECEIVER_PORT=" + rcv_port))
			return
		} else {
			http.Error(w, "No server", 500)
		}
	} else {
		http.Error(w, "No cluster", 500)
	}
}

// handlerMuxServerReceiveTask opens a TCP receiver for a given remote task and
// returns the receiver address. Used in API job mode so the dbjobs script can
// discover where to stream data (backups, logs) without polling the jobs table.
// @Summary Open a TCP receiver for a remote task
// @Description For xtrabackup and mariabackup the answer is the receiver the running physical backup of the server opened (one receiver per backup). For mysqldump (scheduler-jobs-exec-remote lists it) the receiver opens only while a logical backup of the server waits for it, and the answer also carries the dump arguments: base64 of the arguments, one per line, without the connection arguments the DB host provides.
// @Tags DatabaseTasks
// @Param clusterName path string true "Cluster name"
// @Param serverName path string true "Server hostname"
// @Param serverPort path string true "Server port"
// @Param taskname path string true "Task name (xtrabackup, mariabackup, mysqldump, errorlog, etc.)"
// @Success 200 {string} string "RECEIVER_PORT=<port>, for mysqldump RECEIVER_PORT=<port> DUMP_ARGS=<base64>, then LOCK_DDL=1 when dbjobs blocks DDL around the dump client; for cpimport RECEIVER_PORT=<port> CPIMPORT_ARGS=<base64: the token, the database, the table, then cpimport's options, one per line>"
// @Failure 500 {string} string "No remote mysqldump backup waiting on <server>, or for xtrabackup/mariabackup, No physical backup <task> waiting for its stream on <server>"
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/actions/receive-task/{taskname} [post]
func (repman *ReplicationManager) handlerMuxServerReceiveTask(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "No cluster", 500)
		return
	}
	defer mycluster.LogPanicToFile("receive-task")

	node, _, errcode, err := mycluster.SecretLoginCheck(vars, r.Body)
	if err != nil {
		http.Error(w, err.Error(), errcode)
		return
	}
	if node == nil {
		http.Error(w, "No server", 500)
		return
	}

	taskname := vars["taskname"]

	// Determine destination based on task type
	var dest string
	var rcvPort string
	switch config.TaskName(taskname) {
	case config.ConstTaskXB, config.ConstTaskMB:
		// The physical backup of this server opened its receiver when it started (destination,
		// staging and metadata are its own): hand that one out. A second receiver on the same
		// file, left unused, would rewrite the finished backup when its accept deadline ends.
		rcvPort, err = node.PhysicalBackupReceiverPort(taskname)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
	case config.ConstTaskError, config.ConstTaskSlowQuery, config.ConstTaskAuditLog, config.ConstTaskSqlError:
		// Fetched DB log tasks must land in the same canonical, helper-selected
		// files used by scheduler-mode fetches and log tailers (legacy cluster
		// dir or backup-backed dir, per db-log-on-backup-storage), not in the
		// raw backup payload directory, so API-mode and scheduler-mode stay aligned.
		kind, ok := cluster.DBLogKindFromTaskName(config.TaskName(taskname))
		if !ok {
			http.Error(w, "Unknown DB log task: "+taskname, 500)
			return
		}
		rcvPort, err = mycluster.SSTRunReceiverToDBLogFile(node, kind, taskname)
	case config.ConstTaskPgDump:
		// PostgreSQL logical backup streamed by the jobs sidecar, compressed here
		dest = node.PostgresStreamDest(taskname)
		rcvPort, err = mycluster.SSTRunReceiverToGZip(node, dest, cluster.ConstJobCreateFile, taskname)
	case config.ConstTaskDump:
		// logical backup dumped on the DB node by dbjobs (scheduler-jobs-exec-remote),
		// compressed or split here; only for a backup waiting for it, never into a local
		// run's file
		if !node.WaitStreamTaskArmed(r.Context(), taskname, mycluster.RemoteDumpArmTimeout()) {
			http.Error(w, "No remote "+taskname+" backup waiting on "+node.URL, 500)
			return
		}
		rcvPort, err = node.OpenRemoteDumpReceiver(taskname)
		if err != nil {
			break
		}
		args := mycluster.RemoteMysqlDumpArgs(node)
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModSST, config.LvlInfo, "Task receiver port %s opened for %s on %s", rcvPort, taskname, node.Name)
		w.WriteHeader(200)
		answer := "RECEIVER_PORT=" + rcvPort + " DUMP_ARGS=" + args
		if node.MysqldumpLockDDL() {
			answer += " LOCK_DDL=1" // dbjobs blocks DDL around the dump client
		}
		w.Write([]byte(answer))
		return
	case config.ConstTaskPgBaseBackup:
		// PostgreSQL physical backup (tar stream of pg_basebackup), compressed here when the
		// running backup asked for it
		dest = node.PostgresStreamDest(taskname)
		if strings.HasSuffix(strings.TrimSuffix(dest, cluster.BackupStagingSuffix()), ".gz") {
			rcvPort, err = mycluster.SSTRunReceiverToGZip(node, dest, cluster.ConstJobCreateFile, taskname)
		} else {
			rcvPort, err = mycluster.SSTRunReceiverToFile(node, dest, cluster.ConstJobCreateFile, taskname)
		}
	case config.ConstTaskPgStandby, config.ConstTaskPgReseed, config.ConstTaskPgSchemaSync, config.ConstTaskPgReseedLogical:
		// nothing to stream: the sidecar asks which primary the task works against
		target := node.PostgresNextStartTarget(taskname)
		if target == "" {
			http.Error(w, "No primary to follow for "+taskname, 500)
			return
		}
		if taskname == string(config.ConstTaskPgReseedLogical) {
			// and the name of the slot (the subscription's) it creates there
			target += " SLOT=" + mycluster.PostgresSubscriptionNameFor()
		}
		w.WriteHeader(200)
		w.Write([]byte("TARGET=" + target))
		return
	case config.ConstTaskPgWalArchive:
		// an archived WAL segment (or timeline history / backup label file) shipped by the
		// jobs sidecar: one receiver per file, stored with the server's backups
		name := r.URL.Query().Get("name")
		if !cluster.PostgresWalArchiveFileRe.MatchString(name) {
			http.Error(w, "not a WAL archive file name: "+name, 400)
			return
		}
		dest = node.PostgresWalArchiveDir() + name
		if err := os.MkdirAll(node.PostgresWalArchiveDir(), 0750); err != nil {
			http.Error(w, "WAL archive directory: "+err.Error(), 500)
			return
		}
		rcvPort, err = mycluster.SSTRunReceiverToFile(node, dest, cluster.ConstJobCreateFile, taskname)
		go node.PostgresPurgeWalArchive()
	case config.ConstTaskPgRestore, config.ConstTaskPgRestoreLogical:
		// the stored backup goes the other way: the sidecar listens on the server's SST
		// port (WaitAndSendSST streams the file to it as to a dbjobs listener) and learns
		// the primary the restored server follows, none when it is the primary itself
		w.WriteHeader(200)
		w.Write([]byte("LISTEN=" + node.SSTPort + " TARGET=" + node.PostgresNextStartTarget(taskname)))
		return
	case config.ConstTaskCpimport:
		// a CDC version's ColumnStore load (cluster_replplugin_cpimport.go): the receiver is the
		// replication plugin's own, opened before it asked; the answer gives its port and the
		// load's arguments (the token, the database, the table, cpimport's options)
		answer, err := mycluster.CpimportReceiver(node)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModSST, config.LvlInfo, "cpimport receiver given to %s", node.Name)
		w.WriteHeader(200)
		w.Write([]byte(answer))
		return
	case config.ConstTaskReseedXB, config.ConstTaskReseedMB, config.ConstTaskFlashXB, config.ConstTaskFlashMB:
		dest = node.GetMyBackupDirectory() + taskname
		rcvPort, err = mycluster.SSTRunReceiverToFile(node, dest, cluster.ConstJobCreateFile, taskname)
	default:
		// Tasks that don't need a receiver (optimize, restart, stop, start)
		w.WriteHeader(200)
		w.Write([]byte("NO_RECEIVER_NEEDED"))
		return
	}

	if err != nil {
		http.Error(w, "Error opening receiver port: "+err.Error(), 500)
		return
	}

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModSST, config.LvlInfo, "Task receiver port %s opened for %s on %s", rcvPort, taskname, node.Name)
	w.WriteHeader(200)
	w.Write([]byte("RECEIVER_PORT=" + rcvPort))
}

// physicalRestoreJobStateBody is the job-state callback's JSON body, read
// once and reused for both auth (SecretLoginCheck) and, on a "done" report
// for a physical reseed/flashback task, the restore metadata partialRestore()
// (share/configurator/overlay/mariadb/generic/init/dbjobs_new) extracted from the prepared backup. API mode
// has no jobs-table row to carry this in (see the payload-column path used
// in SQL mode, cluster/srv_job_backup.go fetchPhysicalRestoreMeta), so it
// rides in this same HTTP callback instead.
type physicalRestoreJobStateBody struct {
	Restore *cluster.PhysicalRestoreMeta `json:"restore,omitempty"`
	// Result: the task's result (cpimport: its rows, refused rows, exit code, message, preflight)
	Result json.RawMessage `json:"result,omitempty"`
}

// physicalRestoreJobTasks are the task names AfterJobProcess also recognizes
// in SQL mode (cluster/srv_job_backup.go) -- the only ones a "restore" field
// in the body is meaningful for.
var physicalRestoreJobTasks = map[string]bool{
	"reseedxtrabackup":     true,
	"reseedmariabackup":    true,
	"flashbackxtrabackup":  true,
	"flashbackmariabackup": true,
}

// jobStateResult is the "result" member of a job-state body, nil none.
func jobStateResult(decrypted string) json.RawMessage {
	var body physicalRestoreJobStateBody
	if json.Unmarshal([]byte(decrypted), &body) != nil {
		return nil
	}
	return body.Result
}

// handlerMuxServerJobState receives job state updates from the dbjobs script
// in API mode. The script calls this instead of updating the jobs SQL table.
// @Summary Update job state from dbjobs script
// @Tags DatabaseTasks
// @Param clusterName path string true "Cluster name"
// @Param serverName path string true "Server hostname"
// @Param serverPort path string true "Server port"
// @Param taskname path string true "Task name"
// @Param jobstate path string true "Job state: processing, done, error"
// @Description The encrypted body may carry "restore" (a physical reseed's metadata) and "result" (cpimport: rows, errors, exit, message, preflight).
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/actions/job-state/{taskname}/{jobstate} [post]
func (repman *ReplicationManager) handlerMuxServerJobState(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "No cluster", 500)
		return
	}

	node, decrypted, errcode, err := mycluster.SecretLoginCheck(vars, r.Body)
	if err != nil {
		http.Error(w, err.Error(), errcode)
		return
	}
	if node == nil {
		http.Error(w, "No server", 500)
		return
	}

	taskname := vars["taskname"]
	jobstate := vars["jobstate"]

	switch jobstate {
	case "processing":
		node.JobsUpdateState(taskname, "processing", cluster.JobStateRunning, 0)
	case "done":
		result := "completed"
		state := cluster.JobStateSuccess
		if taskname == string(config.ConstTaskPgRestore) {
			// the stored physical backup is on the data volume and the next start armed to
			// restore it: the service restarts, the start script does the rest
			node.SetInReseedBackup("")
			go func(n *cluster.ServerMonitor) {
				if err := mycluster.RestartDatabaseService(n, "", ""); err != nil {
					mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Restore of %s received, its service could not be restarted: %s", n.URL, err)
				}
			}(node)
		}
		if taskname == string(config.ConstTaskPgRestoreLogical) {
			node.SetInReseedBackup("")
		}
		if taskname == string(config.ConstTaskPgReseedLogical) {
			// the data is in place at the snapshot of the slot: subscribe on that slot
			go node.PostgresLogicalReseedFinish()
		}
		if physicalRestoreJobTasks[taskname] {
			// RecoverPhysicalRestore is the same vendor/topology-aware
			// GTID-apply and channel-restart owner SQL mode's
			// AfterJobProcess uses -- API mode has no terminal-job SQL
			// reconciliation to reach that from, so it runs here instead,
			// off this same completion callback. The restore metadata rides
			// inside the encrypted body alongside "secret"/"server", so it
			// must be parsed from SecretLoginCheck's decrypted payload, not
			// the raw (still-encrypted, {"data":"..."}) request body.
			var body physicalRestoreJobStateBody
			if err := json.Unmarshal([]byte(decrypted), &body); err != nil {
				mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn,
					"Could not parse restore metadata in job-state body for %s on %s: %s", taskname, node.URL, err)
			}
			node.SetLastPhysicalRestoreMeta(body.Restore)
			if warning, err := node.RecoverPhysicalRestore(body.Restore); err != nil {
				result = "completed: " + err.Error()
				state = cluster.JobStateErrorAfter
			} else if warning != "" {
				result = "completed: " + warning
			}
			// SQL mode clears the reseeding-in-progress flag inline via
			// AfterJobProcess (JobsReconcileSQL polling the jobs table); API
			// mode has no such table to reconcile from, so this terminal
			// report is the only place left to release it. Without this, the
			// server stays permanently marked as reseeding after every
			// API-mode physical reseed/flashback, blocking all future ones
			// via TrySetInReseedBackup's "already reseeding" guard.
			node.FinishReseedJobState(taskname, "job-finished")
		}
		// Mirrors AfterJobProcess's SQL-mode completion (cluster/srv_job_backup.go):
		// API mode has no terminal-job SQL reconciliation to set the backup
		// cookie from, so it needs the same call here instead. Without it, the
		// backup silently vanishes from the list on the next restart -- see
		// MarkBackupPhysicalDone's doc comment for the full mechanism.
		node.MarkBackupPhysicalDone(taskname)
		node.JobsUpdateState(taskname, result, state, 1)
		if taskname == string(config.ConstTaskCpimport) {
			mycluster.CpimportReported(node, true, jobStateResult(decrypted))
		}
	case "error":
		if strings.HasPrefix(taskname, "pg") && node.HasReseedingState(taskname) {
			// a PostgreSQL reseed or restore that failed in the sidecar releases the state
			node.SetInReseedBackup("")
		}
		if physicalRestoreJobTasks[taskname] {
			// Mirrors JobsCheckErrors' SQL-mode error path (cluster/srv_job.go):
			// a reseed/flashback that ends in error must release the reseeding
			// flag too, or the server is stuck "reseeding" forever with no way
			// to retry.
			node.FinishReseedJobState(taskname, "job-error")
		}
		node.JobsUpdateState(taskname, "error", cluster.JobStateErrorExec, 1)
		if taskname == string(config.ConstTaskCpimport) {
			mycluster.CpimportReported(node, false, jobStateResult(decrypted))
		}
	case "waiting":
		node.JobsUpdateState(taskname, "waiting", cluster.JobStateHalted, 0)
	default:
		http.Error(w, "Unknown state: "+jobstate, 400)
		return
	}

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "API job state: %s=%s on %s", taskname, jobstate, node.URL)
	w.WriteHeader(200)
	w.Write([]byte("ok"))
}

// handlerMuxServerAllowJobsUpgrade handles the HTTP request to allow jobs upgrade on a specific server within a cluster.
// @Summary Allow jobs upgrade on a server
// @Description Flags a specified server within a cluster to allow jobs upgrade by setting a cookie.
// @Tags DatabaseTasks
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string false "Server Port"
// @Success 200 {string} string "Flagged for jobs upgrade"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/jobs-upgrade [get]
func (repman *ReplicationManager) handlerMuxServerAllowJobsUpgrade(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			if node.IsIgnored() {
				http.Error(w, "Server is ignored", 500)
				return
			}

			node.SetWaitJobsUpgradeCookie()
			w.WriteHeader(200)
			w.Write([]byte("Flagged for jobs upgrade"))
			return
		} else {
			http.Error(w, "No server", 500)
		}
	} else {
		http.Error(w, "No cluster", 500)
	}
}

// handlerMuxServerJobsUpgrade handles the HTTP request to upgrade jobs on a specific server within a cluster.
// @Summary Upgrade jobs on a server
// @Description Upgrades jobs on a specified server within a cluster by sending the dbjobs_new file.
// @Tags DatabaseTasks
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string false "Server Port"
// @Success 200 {string} string "Sending dbjobs_new file"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Error sending dbjobs_new file"
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/actions/send-jobs-upgrade [get]
func (repman *ReplicationManager) handlerMuxServerJobsUpgradeSender(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		node, _, errcode, err := mycluster.SecretLoginCheckJobsUpgrade(vars, r.Body)
		if err != nil {
			http.Error(w, err.Error(), errcode)
			return
		}

		if node != nil {
			if cli := jobapi.VersionFromUserAgent(r.UserAgent()); cli != "" {
				node.JobsCliCalled(cli)
			}
			mycluster.SetJobsUpgradeSender(node)
			w.WriteHeader(200)
			w.Write([]byte("Sending dbjobs_new file"))
			return
		} else {
			http.Error(w, "No server", 500)
		}
	} else {
		http.Error(w, "No cluster", 500)
	}
}

// handlerMuxServerJobsCreateTable handles the HTTP request to create a jobs tasks table on a specific server within a cluster.
// @Summary Create jobs tasks table on a server
// @Description Creates a jobs tasks table on a specified server within a cluster if it does not already exist.
// @Tags DatabaseTasks
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Jobs tasks table created"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Error checking jobs tasks table" or "Error creating jobs tasks table"
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/actions/jobs-create-table [post]
func (repman *ReplicationManager) handlerMuxServerJobsCreateTable(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		node, _, errcode, err := mycluster.SecretLoginCheck(vars, r.Body)
		if err != nil {
			http.Error(w, err.Error(), errcode)
			return
		}

		if node != nil {
			if node.IsFailed() {
				http.Error(w, "Server is down", 500)
				return
			}

			// Check if jobs table exists
			err := node.JobsCheckSchedulerTable()
			if err != nil {
				http.Error(w, "Error checking jobs tasks table: "+err.Error(), 500)
				return
			}

			w.WriteHeader(200)
			w.Write([]byte("Jobs tasks table created"))
			return
		} else {
			http.Error(w, "No server", 500)
		}
	} else {
		http.Error(w, "No cluster", 500)
	}
}

// handlerMuxServerIsInErrorState checks if a server is in a specific error state ("ERR or WARN")
// @Summary Check if a server is in a specific error state
// @Description Checks if a specified server within a cluster is currently in a specific error state. Cluster wide error states will not be checked. Use cluster state API for that.
// @Tags DatabaseReplication
// @Produce json
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param serverPort path string true "Server Port"
// @Param state path string true "State to check"
// @Success 200 {string} string "true" or "false"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Error checking server state"
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/is-in-errstate/{errstate} [get]
func (repman *ReplicationManager) handlerMuxServerIsInErrorState(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	errstate := vars["errstate"]
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}

		node := mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
		if node != nil {
			if mycluster.IsInErrorState(errstate, node.URL) {
				w.WriteHeader(http.StatusOK)
				w.Write([]byte("true"))
			} else {
				w.WriteHeader(http.StatusInternalServerError)
				w.Write([]byte("false"))
			}
			return
		} else {
			http.Error(w, "No Server", http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", http.StatusInternalServerError)
	}
}

// handlerMuxServerVariablePreserve handles the HTTP request to preserve a variable difference (keep deployed value) on a specific server within a cluster.
// @Summary Preserve a variable difference on a server
// @Description Marks a variable difference as "preserved" (keep deployed value) on a specified server within a cluster.
// @Tags DatabaseConfig
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param variableName query string true "Variable Name"
// @Success 200 {string} string "Variable preserved successfully"
// @Failure 400 {string} string "Variable name required"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Error preserving variable"
// @Router /api/clusters/{clusterName}/servers/{serverName}/variables-preserve [post]
func (repman *ReplicationManager) handlerMuxServerVariablePreserve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			variableName := r.URL.Query().Get("variableName")
			if variableName == "" {
				http.Error(w, "Variable name required", 400)
				return
			}

			err := node.SetVariablePreserved(variableName)
			if err != nil {
				http.Error(w, fmt.Sprintf("Error preserving variable: %s", err.Error()), 500)
				return
			}

			w.Write([]byte(fmt.Sprintf("Variable %s preserved successfully", variableName)))
			return
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerVariableAccept handles the HTTP request to accept a variable difference (use config value) on a specific server within a cluster.
// @Summary Accept a variable difference on a server
// @Description Marks a variable difference as "accepted" (use config value) on a specified server within a cluster.
// @Tags DatabaseConfig
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param variableName query string true "Variable Name"
// @Success 200 {string} string "Variable accepted successfully"
// @Failure 400 {string} string "Variable name required"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Error accepting variable"
// @Router /api/clusters/{clusterName}/servers/{serverName}/variables-accept [post]
func (repman *ReplicationManager) handlerMuxServerVariableAccept(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			variableName := r.URL.Query().Get("variableName")
			if variableName == "" {
				http.Error(w, "Variable name required", 400)
				return
			}

			err := node.SetVariableAccepted(variableName)
			if err != nil {
				http.Error(w, fmt.Sprintf("Error accepting variable: %s", err.Error()), 500)
				return
			}

			w.Write([]byte(fmt.Sprintf("Variable %s accepted successfully", variableName)))
			return
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerVariableClear handles the HTTP request to clear preservation status from a variable on a specific server within a cluster.
// @Summary Clear variable preservation status on a server
// @Description Removes preservation status from a variable on a specified server within a cluster.
// @Tags DatabaseConfig
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param variableName query string true "Variable Name"
// @Success 200 {string} string "Variable preservation cleared successfully"
// @Failure 400 {string} string "Variable name required"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Error clearing variable preservation"
// @Router /api/clusters/{clusterName}/servers/{serverName}/variables-clear [post]
func (repman *ReplicationManager) handlerMuxServerVariableClear(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			variableName := r.URL.Query().Get("variableName")
			if variableName == "" {
				http.Error(w, "Variable name required", 400)
				return
			}

			err := node.ClearVariablePreservation(variableName)
			if err != nil {
				http.Error(w, fmt.Sprintf("Error clearing variable preservation: %s", err.Error()), 500)
				return
			}

			w.Write([]byte(fmt.Sprintf("Variable %s preservation cleared successfully", variableName)))
			return
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerConfigFiles returns the raw content of the three config override files
// (01_preserved.cnf, 02_delta.cnf, 03_agreed.cnf) for a specific server.
// The files contain origin comments (# preserved:server-specific, # delta:value-differs, etc.)
// that the GUI uses for color-coding.
// @Summary Get config override files for a server
// @Tags Database
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {object} map[string]string "Config file contents"
// @Router /api/clusters/{clusterName}/servers/{serverName}/config-files [get]
func (repman *ReplicationManager) handlerMuxServerConfigFiles(w http.ResponseWriter, r *http.Request) {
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
	node := mycluster.GetServerFromName(vars["serverName"])
	if node == nil {
		http.Error(w, "Server Not Found", http.StatusNotFound)
		return
	}

	readFile := func(name string) string {
		data, err := os.ReadFile(filepath.Join(node.Datadir, name))
		if err != nil {
			return ""
		}
		// a secret variable (s3_secret_key, a password) is never served in clear (F10)
		return config.RedactCnfContent(string(data))
	}

	result := map[string]string{
		"preserved": readFile("01_preserved.cnf"),
		"delta":     readFile("02_delta.cnf"),
		"agreed":    readFile("03_agreed.cnf"),
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

// handlerMuxServerClearDelta resets the 02_delta.cnf file to an empty [mysqld] section.
// Use this when the delta file contains stale or bogus entries (e.g. after repman shutdown
// caused an empty config overwrite).
// @Summary Clear delta config file for a server
// @Tags DatabaseConfig
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Success 200 {string} string "Delta cleared"
// @Router /api/clusters/{clusterName}/servers/{serverName}/config-files-clear-delta [post]
func (repman *ReplicationManager) handlerMuxServerClearDelta(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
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
	node := mycluster.GetServerFromName(vars["serverName"])
	if node == nil {
		http.Error(w, "Server Not Found", http.StatusNotFound)
		return
	}

	deltapath := filepath.Join(node.Datadir, "02_delta.cnf")
	if err := os.WriteFile(deltapath, []byte("[mysqld]\n"), 0644); err != nil {
		http.Error(w, "Failed to clear delta: "+err.Error(), 500)
		return
	}

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"Delta config cleared for server %s via API", node.URL)
	w.Write([]byte("Delta cleared"))
}

// handlerMuxServerVariableSetCustom handles the HTTP request to set a custom value for a variable on a specific server within a cluster.
// @Summary Set custom value for a variable on a server
// @Description Sets a custom preserved value for a variable on a specified server within a cluster. This allows DBAs to manually override variable values like in my.cnf.
// @Tags DatabaseConfig
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param variableName query string true "Variable Name"
// @Param customValue query string true "Custom Value"
// @Success 200 {string} string "Variable custom value set successfully"
// @Failure 400 {string} string "Variable name or custom value required"
// @Failure 403 {string} string "No valid ACL"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Error setting custom variable value"
// @Router /api/clusters/{clusterName}/servers/{serverName}/variables-set-custom [post]
func (repman *ReplicationManager) handlerMuxServerVariableSetCustom(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
		node := mycluster.GetServerFromName(vars["serverName"])
		if node != nil {
			variableName := r.URL.Query().Get("variableName")
			customValue := r.URL.Query().Get("customValue")
			if variableName == "" || customValue == "" {
				http.Error(w, "Variable name and custom value required", 400)
				return
			}

			err := node.SetVariableCustomPreserved(variableName, customValue)
			if err != nil {
				http.Error(w, fmt.Sprintf("Error setting custom variable value: %s", err.Error()), 500)
				return
			}

			w.Write([]byte(fmt.Sprintf("Variable %s custom value set successfully to: %s", variableName, customValue)))
			return
		} else {
			http.Error(w, "Server Not Found", 500)
			return
		}
	} else {
		http.Error(w, "Cluster Not Found", 500)
		return
	}
}

// handlerMuxServerConfigDummySender handles the HTTP request to generate dummy config and send it to the client's receiver port
// @Summary Generate and send dummy config to client receiver port
// @Description Generates dummy configuration and sends it to the specified receiver port on the client side.
// @Tags Database
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server ID <dbxxx / pxxxx> (Without Port) / Server Host (With Port)"
// @Param receiverPort query string true "Client receiver port to send config to"
// @Param receiverHost query string false "Client receiver host (default: use request remote address)"
// @Success 200 {object} map[string]string "Status message"
// @Failure 403 {string} string "No valid ACL"
// @Failure 400 {string} string "Missing receiver port"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Error generating/sending config"
// @Router /api/clusters/{clusterName}/servers/{serverName}/config-dummy-sender [post]
func (repman *ReplicationManager) handlerMuxServerConfigDummySender(w http.ResponseWriter, r *http.Request) {
	repman.handlerMuxServersPortConfigDummySender(w, r)
}

// ConfigSendResponse represents the response when queuing a config send operation
type ConfigSendResponse struct {
	Status  string `json:"status"`
	Message string `json:"message"`
	SSTPort string `json:"sst_port"`
	SSTHost string `json:"sst_host"`
}

// handlerMuxServersPortConfigDummySender handles the HTTP request to generate dummy config and send it to the client's receiver port
// @Summary Generate and send dummy config to client receiver port
// @Description Generates dummy configuration and sends it to the specified receiver port on the client side.
// @Tags Database
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server ID <dbxxx / pxxxx> (Without Port) / Server Host (With Port)"
// @Param serverPort path string false "Server Port"
// @Param receiverPort query string true "Client receiver port to send config to"
// @Param receiverHost query string false "Client receiver host (default: use request remote address)"
// @Success 200 {object} map[string]string "Status message"
// @Failure 403 {string} string "No valid ACL"
// @Failure 400 {string} string "Missing receiver port"
// @Failure 500 {string} string "Cluster Not Found" or "Server Not Found" or "Error generating/sending config"
// @Router /api/clusters/{clusterName}/servers/{serverName}/{serverPort}/config-dummy-sender [post]
func (repman *ReplicationManager) handlerMuxServersPortConfigDummySender(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)
	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "No cluster", 500)
		return
	}

	defer mycluster.LogPanicToFile("config-dummy-sender")

	if mycluster.Conf.APISecureConfig {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return
		}
	}

	// Get the server node
	var node *cluster.ServerMonitor
	if vars["serverPort"] == "" {
		node = mycluster.GetServerFromName(vars["serverName"])
	} else {
		node = mycluster.GetServerFromURL(vars["serverName"] + ":" + vars["serverPort"])
	}

	if node == nil {
		http.Error(w, "No server", 500)
		return
	}

	// Set the cookie to queue the config send
	// The monitor loop will pick this up and handle the actual send
	node.SetWaitDummyConfigSendCookie()

	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"Queued dummy config send for server %s", node.URL)

	// Return success response with SST port information
	response := ConfigSendResponse{
		Status:  "queued",
		Message: fmt.Sprintf("Dummy config send queued for server %s", node.URL),
		SSTPort: node.SSTPort,
		SSTHost: node.Host,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// handlerMuxServerProvision handles the HTTP request to provision a server within a cluster.
// handlerMuxServerReseedRestic handles reseeding using a specific restic snapshot.
// @Summary Reseed a server from restic snapshot
// @Description Reseeds a specified server using the provided restic snapshot ID and method.
// @Description Method accepts logical or physical. Strategy accepts auto, restore, dump, or mount.
// @Description The dump strategy is supported for logical mysqldump and single-file physical backups.
// @Tags DatabaseBackup
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param serverName path string true "Server Name"
// @Param body body ResticReseedRequest true "Reseed request"
// @Success 202 {string} string "Reseed queued successfully"
// @Failure 400 {string} string "Invalid request"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "Cluster or Server Not Found"
// @Failure 409 {string} string "Metadata not ready or reseed already queued"
// @Failure 500 {string} string "Reseed failed"
// @Router /api/clusters/{clusterName}/servers/{serverName}/actions/reseed-restic [post]
func (repman *ReplicationManager) handlerMuxServerReseedRestic(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	clusterName := vars["clusterName"]
	serverName := vars["serverName"]
	if clusterName == "" || serverName == "" {
		http.Error(w, "Invalid cluster or server name", http.StatusBadRequest)
		return
	}
	mycluster := repman.getClusterByName(clusterName)
	if mycluster == nil {
		http.Error(w, "Cluster Not Found", http.StatusNotFound)
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}
	if mycluster.ResticManager == nil {
		http.Error(w, "Restic not configured for this cluster", http.StatusInternalServerError)
		return
	}

	node := mycluster.GetServerFromName(serverName)
	if node == nil {
		http.Error(w, "Server Not Found", http.StatusNotFound)
		return
	}
	var req ResticReseedRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request payload", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.SnapshotID) == "" {
		http.Error(w, "snapshotId is required", http.StatusBadRequest)
		return
	}

	snap := mycluster.ResticManager.GetSnapshot(req.SnapshotID)
	if snap == nil {
		http.Error(w, "Snapshot with given ID not found", http.StatusBadRequest)
		return
	}

	method := strings.ToLower(strings.TrimSpace(req.Method))
	if method == "" {
		method = "logical"
	}
	strategy := strings.ToLower(strings.TrimSpace(req.Strategy))
	if strategy == "" {
		strategy = "auto"
	}
	if err := mycluster.RequireSnapshotMetadataReady(req.SnapshotID); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if method != "logical" && method != "physical" {
		http.Error(w, "Invalid method", http.StatusBadRequest)
		return
	}
	opts := cluster.ResticReseedOptions{
		TempDir:    req.TempDir,
		UseTempDir: req.UseTempDir,
		Cleanup:    req.Cleanup,
		Overwrite:  req.Overwrite,
	}
	queueReq := cluster.ResticReseedRequest{
		SnapshotID: req.SnapshotID,
		Method:     method,
		Strategy:   strategy,
		Options:    opts,
	}
	if err := node.QueueResticReseed(queueReq); err != nil {
		message := fmt.Sprintf("Restic reseed already queued for server %s", node.URL)
		if err.Error() != "restic reseed already queued" {
			message = err.Error()
		}
		mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModRestic, "WARN",
			"Restic reseed queue conflict on %s snapshot=%s method=%s strategy=%s: %s",
			node.URL, req.SnapshotID, method, strategy, message)
		http.Error(w, message, http.StatusConflict)
		return
	}
	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModRestic, "INFO",
		"Queued restic reseed for %s snapshot=%s method=%s strategy=%s",
		node.URL, snap.ShortId, method, strategy)
	mycluster.SetState("WARN0166", state.State{
		ErrType:   "WARNING",
		ErrDesc:   fmt.Sprintf(mycluster.GetErrorList()["WARN0166"], node.URL, snap.ShortId, method, strategy),
		ErrFrom:   "API",
		ServerUrl: node.URL,
	})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	json.NewEncoder(w).Encode(ApiResponse{Success: true, Data: "Reseed queued successfully"})
}

// ResticReseedRequest represents the JSON payload for reseeding from restic.
type ResticReseedRequest struct {
	SnapshotID string `json:"snapshotId"`
	Method     string `json:"method"`
	Strategy   string `json:"strategy,omitempty"`
	TempDir    string `json:"tempDir,omitempty"`
	UseTempDir *bool  `json:"useTempDir,omitempty"`
	Cleanup    *bool  `json:"cleanup,omitempty"`
	Overwrite  string `json:"overwrite,omitempty"`
}

// ── PFS time-machine: historical join-weight snapshots ────────────────────────

// pfsJoinLink is one weighted edge returned by the time-machine endpoint.
// The pair is always stored in canonical order (tableA ≤ tableB) so the
// frontend can key on it without worrying about direction.
type pfsJoinLink struct {
	TableA        string  `json:"tableA"`        // "schema.table"
	TableB        string  `json:"tableB"`        // "schema.table"
	JoinWeightPct float64 `json:"joinWeightPct"` // 0–100
}

// pfsSnapshotWeights is the response object for one hourly snapshot period.
type pfsSnapshotWeights struct {
	Timestamp    string        `json:"timestamp"`    // RFC3339 of the snapshot hour
	SnapshotFile string        `json:"snapshotFile"` // basename of the .jsonl file
	Links        []pfsJoinLink `json:"links"`        // computed join weights for this period
}

// handlerMuxPFSJoinWeightsHistory serves historical join-weight data derived
// from the on-disk PFS snapshot JSONL files so the frontend can render a
// "time-machine" view of how join patterns evolved across snapshot periods.
//
// Route: GET /api/clusters/{clusterName}/servers/{serverName}/pfs-join-weights
//
// Optional query parameters:
//
//	from=YYYYMMDD_HH  — earliest snapshot to include (inclusive, default: all)
//	to=YYYYMMDD_HH    — latest  snapshot to include (inclusive, default: all)
//
// Response: JSON array of pfsSnapshotWeights, sorted oldest-first.
//
// @Summary      Historical PFS join weights
// @Description  Returns per-snapshot join-weight data computed from on-disk PFS JSONL files.
// @Tags         DatabaseSchema
// @Produce      json
// @Param        Authorization  header   string  true  "Bearer token"
// @Param        clusterName    path     string  true  "Cluster name"
// @Param        serverName     path     string  true  "Server name"
// @Param        from           query    string  false "Start hour YYYYMMDD_HH"
// @Param        to             query    string  false "End hour YYYYMMDD_HH"
// @Success      200  {array}   pfsSnapshotWeights
// @Failure      403  {string}  string "No valid ACL"
// @Failure      500  {string}  string "error message"
// @Router       /api/clusters/{clusterName}/servers/{serverName}/pfs-join-weights [get]
func (repman *ReplicationManager) handlerMuxPFSJoinWeightsHistory(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)

	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "cluster not found", http.StatusInternalServerError)
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, mycluster); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}

	node := mycluster.GetServerFromName(vars["serverName"])
	if node == nil {
		http.Error(w, "server not found", http.StatusInternalServerError)
		return
	}

	// Resolve the datadir log directory for this server.
	logDir := node.Datadir + "/log"

	// List all JSONL snapshot files.
	pattern := filepath.Join(logDir, "log_pfs_queries_*.jsonl")
	matches, err := filepath.Glob(pattern)
	if err != nil || len(matches) == 0 {
		// No snapshots yet — return an empty array, not an error.
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte("[]"))
		return
	}

	// Apply optional from/to filters (format: YYYYMMDD_HH).
	fromStr := strings.TrimSpace(r.URL.Query().Get("from"))
	toStr := strings.TrimSpace(r.URL.Query().Get("to"))

	sort.Strings(matches) // lexicographic == chronological for YYYYMMDD_HH

	result := make([]pfsSnapshotWeights, 0, len(matches))
	for _, fpath := range matches {
		base := filepath.Base(fpath)
		// Extract the YYYYMMDD_HH token: log_pfs_queries_YYYYMMDD_HH.jsonl
		// token is everything between the last "_" before the date and ".jsonl"
		token := strings.TrimPrefix(base, "log_pfs_queries_")
		token = strings.TrimSuffix(token, ".jsonl")

		if fromStr != "" && token < fromStr {
			continue
		}
		if toStr != "" && token > toStr {
			continue
		}

		sw, err := computeSnapshotWeights(fpath, base, token)
		if err != nil {
			// Log but don't abort — skip malformed files.
			mycluster.LogModulePrintf(mycluster.Conf.Verbose,
				config.ConstLogModTask, config.LvlWarn,
				"pfs-join-weights: skipping %s: %v", base, err)
			continue
		}
		result = append(result, sw)
	}

	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "\t")
	if err := enc.Encode(result); err != nil {
		http.Error(w, "encoding error", http.StatusInternalServerError)
	}
}

// computeSnapshotWeights reads one JSONL snapshot file, reconstructs the
// execCount map, then calls LoadPFSJoinLinks logic inline to produce a flat
// list of (tableA, tableB, joinWeightPct) triples.
//
// We re-implement the weight computation here (without needing a live DB
// connection) because PFSSnapshotEntry already contains ExecCount and the
// explain cache is stored separately.  The join detection requires the explain
// plans, which we read from the server's in-memory cache — already populated
// when ApplyPFSJoinLinksToSchema ran.  For historical files we do a best-effort
// approach: we use ExecCount × RowsScanned as a proxy weight (no per-row
// explain data available offline), giving a heat map proportional to query
// pressure rather than join selectivity.
func computeSnapshotWeights(fpath, base, token string) (pfsSnapshotWeights, error) {
	// Parse YYYYMMDD_HH → RFC3339 timestamp (UTC, on-the-hour).
	// token format: "20260401_08"
	ts, tsErr := parseSnapshotToken(token)
	if tsErr != nil {
		ts = token // fallback: use raw token as timestamp string
	}

	f, err := os.Open(fpath)
	if err != nil {
		return pfsSnapshotWeights{}, err
	}
	defer f.Close()

	// Read all PFSSnapshotEntry lines.
	type snapshotEntry struct {
		Timestamp   string `json:"timestamp"`
		Digest      string `json:"digest"`
		DigestText  string `json:"digestText"`
		SchemaName  string `json:"schemaName"`
		ExecCount   int64  `json:"execCount"`
		RowsScanned int64  `json:"rowsScanned"`
	}

	type pairKey struct{ a, b string }

	raw := make(map[pairKey]float64)

	scanner := bufio.NewScanner(f)
	// Increase scanner buffer for long digest-text lines.
	scanner.Buffer(make([]byte, 256*1024), 256*1024)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var entry snapshotEntry
		if jsonErr := json.Unmarshal([]byte(line), &entry); jsonErr != nil {
			continue // skip malformed lines
		}
		if entry.ExecCount == 0 || entry.RowsScanned == 0 {
			continue
		}

		// Extract table names mentioned in the digest text.
		// DigestText is a normalised SQL template like:
		//   "SELECT ... FROM `orders` JOIN `customers` ON ..."
		// We pull every back-quoted or bare identifier after FROM / JOIN keywords.
		tables := extractTablesFromDigest(entry.DigestText, entry.SchemaName)
		if len(tables) < 2 {
			continue // no join detectable from digest text alone
		}

		// Weight: executions × rows scanned — proxy for join pressure.
		weight := float64(entry.ExecCount) * float64(entry.RowsScanned)

		// Emit one edge for every pair of tables in the query.
		// For N tables this is O(N²) but N is very small in practice (2–6).
		for i := 0; i < len(tables); i++ {
			for j := i + 1; j < len(tables); j++ {
				pk := pairKey{tables[i], tables[j]}
				if pk.b < pk.a {
					pk.a, pk.b = pk.b, pk.a
				}
				raw[pk] += weight
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return pfsSnapshotWeights{}, err
	}

	// Normalise to percentage.
	total := 0.0
	for _, w := range raw {
		total += w
	}

	links := make([]pfsJoinLink, 0, len(raw))
	for pair, w := range raw {
		pct := 0.0
		if total > 0 {
			pct = w / total * 100.0
		}
		links = append(links, pfsJoinLink{
			TableA:        pair.a,
			TableB:        pair.b,
			JoinWeightPct: pct,
		})
	}

	// Sort by weight descending so the frontend can render a ranked list.
	sort.Slice(links, func(i, j int) bool {
		return links[i].JoinWeightPct > links[j].JoinWeightPct
	})

	return pfsSnapshotWeights{
		Timestamp:    ts,
		SnapshotFile: base,
		Links:        links,
	}, nil
}

// extractTablesFromDigest pulls schema-qualified table names out of a PFS
// digest text.  It looks for identifiers immediately after FROM, JOIN, UPDATE,
// INTO, and TABLE keywords, then qualifies them with schemaName when no schema
// prefix is present.
//
// The digest text uses `backtick` quoting.  Examples:
//
//	"SELECT ... FROM `orders` JOIN `customers` ON ..."
//	"SELECT ... FROM `mydb`.`orders` AS `o` JOIN `mydb`.`items` ..."
func extractTablesFromDigest(digestText, defaultSchema string) []string {
	if digestText == "" {
		return nil
	}

	// Normalise: lower-case, strip backticks.
	text := strings.ToLower(digestText)
	text = strings.ReplaceAll(text, "`", "")

	// Keywords that immediately precede a table reference.
	const kwPattern = `\b(?:from|join|update|into|table)\s+`
	// We use a simple word-boundary scan instead of regexp to avoid importing
	// regexp here (it's already imported in the file but we keep this pure).
	triggers := []string{"from ", "join ", "update ", "into ", "table "}

	seen := make(map[string]bool)
	var out []string

	for _, trigger := range triggers {
		pos := 0
		for {
			idx := strings.Index(text[pos:], trigger)
			if idx < 0 {
				break
			}
			start := pos + idx + len(trigger)
			// Skip leading whitespace.
			for start < len(text) && text[start] == ' ' {
				start++
			}
			// Read the identifier: stop at whitespace, comma, paren, or operator.
			end := start
			for end < len(text) && !strings.ContainsRune(" \t\n\r,()", rune(text[end])) {
				end++
			}
			if end <= start {
				pos = pos + idx + 1
				continue
			}
			ident := text[start:end]
			// Strip alias keyword: "orders as o" → just "orders"
			if i := strings.Index(ident, " as "); i > 0 {
				ident = ident[:i]
			}
			// Qualify with default schema if no dot present.
			if !strings.Contains(ident, ".") && defaultSchema != "" {
				ident = defaultSchema + "." + ident
			}
			// Skip PFS pseudo-tables and placeholders.
			if strings.HasPrefix(ident, "?") || strings.HasPrefix(ident, "(") ||
				ident == "dual" || ident == "" {
				pos = pos + idx + 1
				continue
			}
			if !seen[ident] {
				seen[ident] = true
				out = append(out, ident)
			}
			pos = pos + idx + 1
		}
	}
	_ = kwPattern // referenced above in comment only
	return out
}

// parseSnapshotToken converts a "YYYYMMDD_HH" token to an RFC3339 UTC string.
func parseSnapshotToken(token string) (string, error) {
	// Expected format: "20260401_08"
	t, err := time.Parse("20060102_15", token)
	if err != nil {
		return "", err
	}
	return t.UTC().Format(time.RFC3339), nil
}

// secretLoginTokenMinutes is the lifetime of a one-time secret-login's token, 15 when unset.
func secretLoginTokenMinutes(v int) int {
	if v <= 0 {
		return 15
	}
	return v
}

// secretLoginTokenLifetime is the lifetime of the service tokens: a secret-login's (the jobs
// script) and a `system` login's (the compute sensor).
func (repman *ReplicationManager) secretLoginTokenLifetime() time.Duration {
	return time.Minute * time.Duration(secretLoginTokenMinutes(repman.Conf.APISecretLoginTokenTimeout))
}
