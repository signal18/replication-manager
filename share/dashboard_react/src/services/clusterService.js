import { getApi } from './apiHelper'

export const clusterService = {
  getClusterDerivedApps,
  getReplicationPluginStream,
  // Cluster data APIs
  getClusterData,
  getClusterAlerts,
  getClusterLogs,
  getClusterLogHistory,
  getClusterMaster,
  getClusterServers,
  getClusterRows,
  replicationLinkAction,
  reloadReplicationPluginIndex,
  reloadApp,
  getClusterProxies,
  getClusterCertificates,
  getTopProcess,
  getOpenSVCStats,
  getOpenSVCPools,
  getKubeStorageClasses,
  getBackups,
  getBackupStats,
  deleteBackup,
  discoverBackups,
  getBinlogCopies,
  getBackupCandidates,
  registerBackup,
  registerBackupChange,
  unregisterBackup,
  archiveBackup,
  reseedFromBackup,
  verifyBackup,
  getBackupVerificationServer,
  markBackupVerificationServer,
  getJobs,
  getShardSchema,
  getSchemaEvents,
  getQueryRules,
  getServerLostEvents,
  getVolumeSnapshots,
  getVolumeSnapshotPlugins,
  setVolumeSnapshotPluginSettings,
  getReplicationPluginSettings,
  setReplicationPluginSettings,
  takeVolumeSnapshot,
  deleteVolumeSnapshot,
  snapbackVolume,
  rejoinCluster,

  // Restic management APIs
  getResticSnapshot,
  getResticStats,
  purgeResticSnapshot,
  purgeResticByPolicy,
  getResticCurrentTask,
  getResticQueue,
  resticQueueResume,
  resticQueuePause,
  resticQueueMove,
  resticQueueCancel,
  resticQueueReset,
  resticMountToggle,
  getResticMountStatus,
  resticInitRepo,
  resticCheckConfig,
  resticCopyRepo,
  resticWipeRepo,
  getArchiveList,
  getSecretKvList,
  getReplicationPluginIndexList,
  putReplicationPluginIndex,
  removeReplicationPluginIndex,
  reinitReplicationPlugin,
  resetReplicationStream,
  rotateSpiderLinks,
  cdcLinkAction,
  dropReplicationFeedSourceObjects,
  putSecretKv,
  switchSecretKv,
  removeSecretKv,
  pruneSecretHistory,
  getArchiveOffers,
  addArchive,
  editArchive,
  renameArchive,
  attachArchive,
  getArchiveSnapshots,
  forgetArchiveSnapshot,
  snapbackArchive,
  releaseSnapback,
  detachArchive,
  removeArchive,
  sizeArchive,
  rebuildBackupCatalogue,
  dropMissingCatalogueSnapshots,
  resticCreateBucket,

  // Security / workload remediation APIs
  fixSecState,
  runServerAction,
  switchClusterSetting,

  // Cluster management APIs
  checksumAllTables,
  checksumCancel,
  checksumRepairAllTables,
  analyzeAllTables,
  switchOverCluster,
  failOverCluster,
  resetFailOverCounter,
  resetSLA,
  toggleTraffic,
  toggleTrafficStaging,
  addServer,
  dropServer,
  dropServerByName,
  previewPeerAppImport,
  applyPeerAppImport,
  provisionCluster,
  startClusterServices,
  stopClusterServices,
  unProvisionCluster,
  setCredentials,
  rotateDBCredential,
  rollingOptimize,
  rollingAction,
  rollingUpgradePlan,
  createChildCluster,
  rotateCertificates,
  reloadCertificates,
  cancelRollingRestart,
  cancelRollingReprov,
  startIntervention,
  endIntervention,
  setActiveStatus,
  bootstrapMasterSlave,
  bootstrapMasterSlaveNoGtid,
  bootstrapMultiMaster,
  bootstrapMultiMasterRing,
  bootstrapMultiTierSlave,
  configReload,
  configDiscoverDB,
  configDynamic,
  refreshStaging,
  reseedStagingFromParent,

  // Server management APIs
  switchMaintenanceMode,
  jobsUpgrade,
  promoteToLeader,
  setAsUnrated,
  setAsPreferred,
  setAsIgnored,
  reseedLogicalFromBackup,
  reseedLogicalFromMaster,
  reseedPhysicalFromBackup,
  reseedFromResticSnapshot,
  flushLogs,
  physicalBackupMaster,
  logicalBackup,
  stopDatabase,
  abortDatabase,
  clearDatabase,
  startDatabase,
  restartDatabase,
  upgradeDatabase,
  hostActionDatabase,
  getHostStatusDatabase,
  provisionDatabase,
  unprovisionDatabase,
  updateOpensvcTemplate,
  runRemoteJobs,
  optimizeServer,
  upgradeSystemTables,
  skipReplicationEvent,
  toggleInnodbMonitor,
  toggleSlowQueryCapture,
  startSlave,
  stopSlave,
  toggleReadOnly,
  resetMaster,
  resetSlaveAll,
  cancelServerJob,

  // Proxy management APIs
  provisionProxy,
  unprovisionProxy,
  startProxy,
  stopProxy,
  restartProxy,
  abortProxy,
  clearProxy,
  stagingProxy,

  // Database service APIs
  getDatabaseService,
  getQueryExplainPFS,
  preserveVariable,
  getServerConfigFiles,
  clearServerDelta,
  setCustomVariableValue,
  updateLongQueryTime,
  toggleDatabaseActions,
  checksumTable,
  alterEngine,
  rebalanceColumnstore,
  checksumRepairTable,
  checksumSchema,
  checksumRepairSchema,
  analyzeTable,
  analyzeSchema,
  killThread,
  killQuery,
  monitorAllSchemas,

  // Test run APIs
  runSysbench,
  cleanupSysbench,
  stopSysbench,
  getSysbenchHistory,
  runRegressionTests,

  // User management APIs
  addUser,
  updateGrants,
  dropUser,
  clusterSubscribe,
  clusterUnsubscribe,
  acceptSubscription,
  rejectSubscription,
  sendCredentials,
  rotateUserPassword,
  endSubscription,

  subscribeExternalRole,
  quoteExternalRole,
  acceptExternalRole,
  refuseExternalRole,
  endExternalRole,

  addClusterShard,

  // App management APIs
  dropApp,
  getClusterApps,
  provisionApp,
  unprovisionApp,
  updateRoutesApp,
  updateOpenSVCConfigApp,
  startApp,
  stopApp,
  restartApp,
  abortApp,
  clearApp,
  getAppService,
  resolveTemplateVariables,
  addDeployment,
  dropDeployment,
  deploymentFieldChange,
  deploymentFieldIndexAdd,
  deploymentFieldIndexDrop,
  storageFieldChange,
  storageFieldIndexAdd,
  storageFieldIndexDrop,

  connectDockerRegistry,
  getClusterPlugins,

  // S3 provider CRUD APIs
  addS3Provider,
  modifyS3Provider,
  dropS3Provider,
  getS3ProviderReferences,

  // S3 provider sync APIs
  syncS3ProviderPreview,
  syncS3ProviderApply,

  // User-issued API tokens (issue #1835)
  getApiTokens,
  createApiToken,
  revokeApiToken,
  getClusterApiTokens,
}

//#region User-issued API tokens
function getApiTokens(baseURL) {
  return getApi(baseURL).get('tokens')
}
function createApiToken({ label, grants, clusters, expireDays }, baseURL) {
  return getApi(baseURL).post('tokens', { label, grants, clusters, expireDays })
}
function revokeApiToken(tokenId, baseURL) {
  return getApi(baseURL).delete(`tokens/${tokenId}`)
}
function getClusterApiTokens(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/tokens`)
}
//#endregion

//#region Cluster data APIs
function getClusterData(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}`)
}

function getClusterAlerts(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/topology/alerts`)
}

function getClusterMaster(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/topology/master`)
}

function getClusterServers(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/topology/servers`)
}

// the rows of the servers table (MONITOR_PLUGIN.md, the row of a monitored object)
function getClusterRows(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/topology/rows`)
}

// one link of a server: stop, start, skip-event, reset-positions ("default": the unnamed channel)
function replicationLinkAction(clusterName, serverId, link, action, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/servers/${serverId}/replication-link-actions/${encodeURIComponent(link || 'default')}/${action}`)
}

// one index reloaded from its source
function reloadReplicationPluginIndex(clusterName, indexName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/replication-plugin-index-actions/reload/${encodeURIComponent(indexName)}`)
}

// an app reloads its configuration (its template's reload command)
function reloadApp(clusterName, appId, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/apps/${appId}/actions/reload`)
}

function getClusterProxies(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/topology/proxies`)
}

function getClusterLogs(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/topology/http-logs`)
}

// getClusterLogHistory reads on-disk log history (beyond the in-memory ring
// buffer) for logType ('general' or 'task' - the only history-backed types,
// see server/api_cluster.go's handlerMuxWebLog) by adding since/until to the
// same typed endpoint. params: { since, until, level, module, text, limit }.
function getClusterLogHistory(clusterName, logType, params, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/topology/logs/${logType}`, params)
}

function getClusterCertificates(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/certificates`)
}

function getTopProcess(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/top`)
}

function getOpenSVCStats(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/opensvc-stats`)
}

function getOpenSVCPools(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/opensvc-pools`)
}

function getKubeStorageClasses(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/kube-storage-classes`)
}

function getBackups(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/backups`)
}

function getBackupStats(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/backups/stats`)
}

function discoverBackups(clusterName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/backups/discover`)
}

// what the backup discovery found: the candidates per server and the registered backups changed since
function getBackupCandidates(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/backups/candidates`)
}

// per server, the log copies its backup directory holds: number, lowest, highest (#2091)
function getBinlogCopies(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/backups/binlog-copies`)
}

function registerBackup(clusterName, server, path, takenAt, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/backups/register`, { server, path, takenAt: takenAt || '' })
}

function registerBackupChange(clusterName, backupId, takenAt, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/backups/${backupId}/register`, { takenAt: takenAt || '' })
}

// archives a registered backup (#2108): removeOriginal and verifyRestore are opt-in
function archiveBackup(clusterName, backupId, removeOriginal, verifyRestore, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/backups/${backupId}/archive`, { removeOriginal: !!removeOriginal, verifyRestore: !!verifyRestore })
}

function unregisterBackup(clusterName, backupId, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/backups/${backupId}/unregister`)
}

function reseedFromBackup(clusterName, serverId, backupId, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/servers/${serverId}/actions/reseed/backup/${backupId}`)
}

function deleteBackup(clusterName, backupId, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/backups/${backupId}/delete`)
}

function verifyBackup(clusterName, backupId, level, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/backups/${backupId}/verify/${level}`)
}

function getBackupVerificationServer(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/backups/verification-server`)
}

function markBackupVerificationServer(clusterName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/backups/verification-server/mark`)
}

function getResticSnapshot(clusterName, baseURL, filter) {
  const params = new URLSearchParams()
  if (filter) {
    params.append('filter', filter)
  }
  const query = params.toString() ? `?${params.toString()}` : ''
  return getApi(baseURL).get(`clusters/${clusterName}/restic/snapshots${query}`)
}

function getResticStats(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/restic/stats`)
}

// Volume snapshots of a server's data volume (#2443)
function getVolumeSnapshots(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/volume-snapshots`)
}

// The snapshot plugins of a cluster and the settings of the external ones (#2456)
function getVolumeSnapshotPlugins(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/volume-snapshot-plugins`)
}

function setVolumeSnapshotPluginSettings(clusterName, plugin, body, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/volume-snapshot-plugin-actions/set/${encodeURIComponent(plugin)}`, body)
}

// The settings of the replication plugins, as their manifests declare them
function getReplicationPluginSettings(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/replication-plugin-settings`)
}

function setReplicationPluginSettings(clusterName, plugin, body, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/replication-plugin-actions/set-settings/${encodeURIComponent(plugin)}`, body)
}

function takeVolumeSnapshot(clusterName, serverId, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/servers/${serverId}/actions/volume-snapshot-take`)
}

function deleteVolumeSnapshot(clusterName, serverId, name, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/servers/${serverId}/actions/volume-snapshot-delete/${encodeURIComponent(name)}`)
}

function snapbackVolume(clusterName, serverId, name, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/servers/${serverId}/actions/volume-snapback/${encodeURIComponent(name)}`)
}

function getServerLostEvents(clusterName, serverId, { file = 'forward', pos = 0, bytes = 262144, ts = 0 } = {}, baseURL) {
  const tsParam = ts ? `&ts=${ts}` : ''
  return getApi(baseURL).get(
    `clusters/${clusterName}/servers/${serverId}/lost-events?file=${file}&pos=${pos}&bytes=${bytes}${tsParam}`
  )
}

// Destructive rejoin methods use the /actions/unsafe-rejoin verb (needs the
// cluster-rejoin-unsafe grant); safe methods use /actions/rejoin. Keep in sync with
// the backend crash.go IsUnsafeRejoinMethod.
const UNSAFE_REJOIN_METHODS = ['ignore-delta-force', 'bootstrap-repli-ftwrl', 'reset-master-reslave']

// Explicit operator rejoin — a CLUSTER-level action. No server: the cluster resolves
// the diverged master from its own crash history. Verb carries the grant tier.
function rejoinCluster(clusterName, method, baseURL) {
  const verb = UNSAFE_REJOIN_METHODS.includes(method) ? 'unsafe-rejoin' : 'rejoin'
  return getApi(baseURL).post(`clusters/${clusterName}/actions/${verb}/${method}`)
}

function getJobs(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/jobs`)
}

function getShardSchema(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/schema`)
}

function getSchemaEvents(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/schema/events`)
}

function getQueryRules(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/queryrules`)
}
//#endregion Cluster data APIs

//#region Cluster management APIs
function checksumAllTables(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/actions/checksum-all-tables`)
}

function checksumCancel(clusterName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/actions/checksum-cancel`)
}

function checksumRepairAllTables(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/actions/checksum-repair-all-tables`)
}

function analyzeAllTables(clusterName, persistent, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/actions/analyze-all-tables/${persistent}`)
}

function switchOverCluster(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/actions/switchover`)
}

function failOverCluster(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/actions/failover`)
}

function resetFailOverCounter(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/actions/reset-failover-control`)
}

function resetSLA(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/actions/reset-sla`)
}

function toggleTraffic(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/settings/actions/switch/database-heartbeat`)
}

function toggleTrafficStaging(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/settings/actions/switch/database-heartbeat-staging`)
}

function addServer(clusterName, host, port, monitorType, tag, dockerRegistry = {}, baseURL) {
  if (monitorType === 'app') {
    return getApi(baseURL).post(`clusters/${clusterName}/actions/addserver/${host}/${port}/${monitorType}/${tag}`, {
      ...dockerRegistry
    })
  } else if (!monitorType) {
    return getApi(baseURL).get(`clusters/${clusterName}/actions/addserver/${host}/${port}`)
  } else if (!tag) {
    return getApi(baseURL).get(`clusters/${clusterName}/actions/addserver/${host}/${port}/${monitorType}`)
  } else {
    return getApi(baseURL).get(`clusters/${clusterName}/actions/addserver/${host}/${port}/${monitorType}/${tag}`)
  }
}

function dropServer(clusterName, host, port, type, baseURL) {
  if (type) {
    return getApi(baseURL).get(`clusters/${clusterName}/actions/dropserver/${host}/${port}/${type}`)
  }
  return getApi(baseURL).get(`clusters/${clusterName}/actions/dropserver/${host}/${port}`)
}

function dropServerByName(clusterName, serverName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/actions/dropserver/${serverName}`)
}

function previewPeerAppImport(clusterName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/apps/peer-import/preview`)
}

function applyPeerAppImport(clusterName, apps, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/apps/peer-import/apply`, { apps })
}

function dropApp(clusterName, host, port, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/apps/${host}/${port}/actions/drop`)
}

function provisionCluster(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/services/actions/provision`)
}

// startClusterServices starts every failed service of the cluster (databases, then proxies, then
// apps), in the background: the plan comes back at once
function startClusterServices(clusterName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/services/actions/start`)
}

// stopClusterServices holds the cluster's failover, then stops its running services (apps, proxies,
// replicas, the master last), in the background; the hold stays until a start of the services
function stopClusterServices(clusterName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/services/actions/stop`)
}

function unProvisionCluster(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/services/actions/unprovision`)
}

function setCredentials(clusterName, credentialType, credential, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/settings/actions/set/${credentialType}/${credential}`)
}

function rotateDBCredential(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/actions/rotate-passwords`)
}

function rollingOptimize(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/actions/optimize`)
}

function rollingAction(clusterName, action, baseURL, target) {
  const q = action === 'upgrade' && target ? `?target=${encodeURIComponent(target)}` : ''
  return getApi(baseURL).post(`clusters/${clusterName}/actions/rolling/${action}${q}`)
}

// Staging (#1988) or child (#1997) cluster of a cluster: confirm false returns the
// plan, true creates. kind is staging or child.
function createChildCluster(clusterName, kind, { name, dbImage, dbCount, dbu, topology, destination, tables, s3Provider, mode, indexes, confirm }, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/actions/create-${kind}`, { name, dbImage, dbCount, dbu, topology, destination, tables, s3Provider, mode, indexes, confirm })
}
function rollingUpgradePlan(clusterName, target, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/actions/rolling/upgrade/plan?target=${encodeURIComponent(target || 'patch')}`)
}

function rotateCertificates(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/actions/certificates-rotate`)
}

function reloadCertificates(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/actions/certificates-reload`)
}

function cancelRollingRestart(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/actions/cancel-rolling-restart`)
}

function cancelRollingReprov(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/actions/cancel-rolling-reprov`)
}

function startIntervention(clusterName, reason, baseURL, startAt, endAt) {
  return getApi(baseURL).post(`clusters/${clusterName}/actions/intervention-start`, { reason, startAt, endAt })
}

function endIntervention(clusterName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/actions/intervention-end`)
}

function setActiveStatus(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/actions/set-active-status`)
}

function bootstrapMasterSlave(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/actions/replication/bootstrap/master-slave`)
}

function bootstrapMasterSlaveNoGtid(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/actions/replication/bootstrap/master-slave-no-gtid`)
}

function bootstrapMultiMaster(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/actions/replication/bootstrap/multi-master`)
}

function bootstrapMultiMasterRing(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/actions/replication/bootstrap/multi-master-ring`)
}

function bootstrapMultiTierSlave(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/actions/replication/bootstrap/multi-tier-slave`)
}

function configReload(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/settings/actions/reload`)
}

function configDiscoverDB(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/settings/actions/discover`)
}

function configDynamic(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/settings/actions/apply-dynamic-config`)
}

function refreshStaging(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/actions/staging-refresh`)
}

function reseedStagingFromParent(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/actions/staging-reseed-from-parent`)
}
//#endregion Cluster management APIs

//#region Server management APIs
// Hits actions/maintenance, which toggles (server.SwitchMaintenance) -- not a
// dedicated set action, hence the switch* name rather than set*.
function switchMaintenanceMode(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/maintenance`)
}

function jobsUpgrade(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/jobs-upgrade`)
}

function promoteToLeader(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/switchover`)
}

function setAsUnrated(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/set-unrated`)
}

function setAsPreferred(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/set-prefered`)
}

function setAsIgnored(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/set-ignored`)
}

function reseedLogicalFromBackup(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/reseed/logicalbackup`)
}

function reseedLogicalFromMaster(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/reseed/logicalmaster`)
}

function reseedPhysicalFromBackup(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/reseed/physicalbackup`)
}

function reseedFromResticSnapshot(clusterName, serverId, snapshotId, method, strategy, cleanup, tempDir, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/servers/${serverId}/actions/reseed-restic`, {
    snapshotId,
    method,
    strategy,
    cleanup,
    tempDir
  })
}

function flushLogs(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/flush-logs`)
}

function physicalBackupMaster(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/backup-physical`)
}

function logicalBackup(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/backup-logical`)
}

function stopDatabase(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/stop`)
}

function abortDatabase(clusterName, serverId, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/servers/${serverId}/actions/abort`)
}

function clearDatabase(clusterName, serverId, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/servers/${serverId}/actions/clear`)
}

function startDatabase(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/start`)
}

function restartDatabase(clusterName, serverId, rid, baseURL) {
  const params = rid ? `?rid=${encodeURIComponent(rid)}` : ''
  return getApi(baseURL).post(`clusters/${clusterName}/servers/${serverId}/actions/restart${params}`)
}

function upgradeDatabase(clusterName, serverId, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/servers/${serverId}/actions/upgrade`)
}

// the host (VM) of a server, on an orchestrator that drives the hosts (proxmox)
function hostActionDatabase(clusterName, serverId, action, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/servers/${serverId}/actions/host-${action}`)
}

function getHostStatusDatabase(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/host-status`)
}

function provisionDatabase(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/provision`)
}

function unprovisionDatabase(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/unprovision`)
}

function updateOpensvcTemplate(clusterName, serverId, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/servers/${serverId}/actions/update-opensvc-template`)
}

function runRemoteJobs(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/run-jobs`)
}

function optimizeServer(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/optimize`)
}

// #2022: the jobs container runs mariadb-upgrade --upgrade-system-tables on this server
function upgradeSystemTables(clusterName, serverId, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/servers/${serverId}/actions/upgrade-system-tables`)
}

function skipReplicationEvent(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/skip-replication-event`)
}

function toggleInnodbMonitor(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/toggle-innodb-monitor`)
}

function toggleSlowQueryCapture(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/toggle-slow-query-capture`)
}

function startSlave(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/start-slave`)
}

function stopSlave(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/stop-slave`)
}

function toggleReadOnly(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/toggle-read-only`)
}

function resetMaster(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/reset-master`)
}

function resetSlaveAll(clusterName, serverId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/reset-slave-all`)
}

function cancelServerJob(clusterName, serverId, taskName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverId}/actions/job-cancel/${taskName}`)
}
//#endregion Server management APIs

//#region Proxy management APIs
function provisionProxy(clusterName, proxyId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/proxies/${proxyId}/actions/provision`)
}

function unprovisionProxy(clusterName, proxyId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/proxies/${proxyId}/actions/unprovision`)
}

function startProxy(clusterName, proxyId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/proxies/${proxyId}/actions/start`)
}

function stopProxy(clusterName, proxyId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/proxies/${proxyId}/actions/stop`)
}

function restartProxy(clusterName, proxyId, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/proxies/${proxyId}/actions/restart`)
}

function abortProxy(clusterName, proxyId, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/proxies/${proxyId}/actions/abort`)
}

function clearProxy(clusterName, proxyId, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/proxies/${proxyId}/actions/clear`)
}

function stagingProxy(clusterName, proxyId, isStaging, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/proxies/${proxyId}/actions/staging/${isStaging}`)
}
//#endregion Proxy management APIs

//#region Database service APIs
function getDatabaseService(clusterName, serviceName, dbId, baseURL, queryParams = {}) {
  let path = `clusters/${clusterName}/servers/${dbId}/${serviceName}`

  // Build query string from queryParams object
  const queryString = Object.keys(queryParams)
    .filter((key) => queryParams[key] !== undefined && queryParams[key] !== null && queryParams[key] !== '')
    .map((key) => `${encodeURIComponent(key)}=${encodeURIComponent(queryParams[key])}`)
    .join('&')

  if (queryString) {
    path += `?${queryString}`
  }

  return getApi(baseURL).get(path)
}

function getQueryExplainPFS(clusterName, dbId, queryDigest, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${dbId}/queries/${queryDigest}/actions/explain-pfs`)
}

function preserveVariable(clusterName, dbId, variableName, action, baseURL) {
  // action can be 'preserve', 'accept', or 'clear'
  return getApi(baseURL).post(
    `clusters/${clusterName}/servers/${dbId}/variables-${action}?variableName=${encodeURIComponent(variableName)}`
  )
}

function getServerConfigFiles(clusterName, serverName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${serverName}/config-files`)
}

function clearServerDelta(clusterName, serverName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/servers/${serverName}/config-files-clear-delta`)
}

function setCustomVariableValue(clusterName, dbId, variableName, customValue, baseURL) {
  // Set a custom preserved value for a variable
  return getApi(baseURL).post(
    `clusters/${clusterName}/servers/${dbId}/variables-set-custom?variableName=${encodeURIComponent(variableName)}&customValue=${encodeURIComponent(customValue)}`
  )
}

function updateLongQueryTime(clusterName, dbId, time, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${dbId}/actions/set-long-query-time/${time}`)
}

function toggleDatabaseActions(clusterName, serviceName, dbId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${dbId}/actions/${serviceName}`)
}

function killThread(clusterName, dbId, queryDigest, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${dbId}/queries/${queryDigest}/actions/kill-thread`)
}

function killQuery(clusterName, dbId, queryDigest, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${dbId}/queries/${queryDigest}/actions/kill-query`)
}

// Storage engine switch (#1999): one table when a table is given, else every table of
// engineFrom (optionally of one schema). confirm false returns the plan.
function alterEngine({ clusterName, schema, table, engineFrom, engineTo, confirm }, baseURL) {
  if (table) {
    return getApi(baseURL).post(`clusters/${clusterName}/schema/${schema}/${table}/actions/alter-engine/${engineTo}`, { confirm })
  }
  return getApi(baseURL).post(`clusters/${clusterName}/actions/alter-engine`, { engineFrom, engineTo, schema, confirm })
}

// ColumnStore rebalance (#2008): one table when a table is given, else every ColumnStore
// table not on every dbroot (optionally of one schema). confirm false returns the plan.
function rebalanceColumnstore({ clusterName, schema, table, confirm }, baseURL) {
  if (table) {
    return getApi(baseURL).post(`clusters/${clusterName}/schema/${schema}/${table}/actions/columnstore-rebalance`, { confirm })
  }
  return getApi(baseURL).post(`clusters/${clusterName}/actions/columnstore-rebalance`, { schema, confirm })
}
function checksumTable(clusterName, schema, table, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/schema/${schema}/${table}/actions/checksum-table`)
}

function checksumRepairTable(clusterName, schema, table, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/schema/${schema}/${table}/actions/checksum-repair-table`)
}

function checksumSchema(clusterName, schema, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/schema/${schema}/all/actions/checksum-schema`)
}

function checksumRepairSchema(clusterName, schema, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/schema/${schema}/all/actions/checksum-repair-schema`)
}

function analyzeTable(clusterName, schema, table, persistent, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/schema/${schema}/${table}/actions/analyze-table/${persistent}`)
}

function analyzeSchema(clusterName, schema, persistent, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/schema/${schema}/all/actions/analyze-schema/${persistent}`)
}

function monitorAllSchemas(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/actions/monitor-schemas`)
}

//#endregion Database service APIs

//#region Test run APIs
function runSysbench(clusterName, threads, baseURL, test, time, tables, steps) {
  const params = `threads=${threads}` + (test ? `&test=${test}` : '') + (time ? `&time=${time}` : '') + (tables ? `&tables=${tables}` : '') + (steps ? `&steps=${steps}` : '')
  return getApi(baseURL).get(`clusters/${clusterName}/actions/sysbench?${params}`)
}

function cleanupSysbench(clusterName, test, baseURL, tables) {
  const params = [test ? `test=${test}` : '', tables ? `tables=${tables}` : ''].filter(Boolean).join('&')
  const query = params ? `?${params}` : ''
  return getApi(baseURL).post(`clusters/${clusterName}/actions/sysbench-cleanup${query}`)
}

function runRegressionTests(clusterName, testName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/tests/actions/run/${testName}`)
}

function stopSysbench(clusterName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/actions/sysbench-stop`)
}

function getSysbenchHistory(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/topology/logs/sysbench`)
}
//#endregion Test run APIs

//#region User management APIs
function addUser(clusterName, username, grants, roles, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/users/add`, { username, grants, roles })
}

function updateGrants(clusterName, username, grants, roles, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/users/update`, { username, grants, roles })
}

function dropUser(clusterName, username, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/users/drop`, { username })
}

function rotateUserPassword(clusterName, username, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/users/rotate-password`, { username })
}

function sendCredentials(clusterName, username, type, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/users/send-credentials`, { username, type })
}

//#Peer subscription APIs
function clusterSubscribe(clusterName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/subscribe`)
}

function clusterUnsubscribe(username, clusterName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/unsubscribe`, { username })
}

function acceptSubscription(clusterName, username, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/sales/accept-subscription`, { username })
}

function rejectSubscription(clusterName, username, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/sales/refuse-subscription`, { username })
}

function endSubscription(clusterName, username, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/sales/end-subscription`, { username })
}

function subscribeExternalRole(clusterName, username, roles, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/ext-role/subscribe`, { username, roles })
}

function quoteExternalRole(clusterName, username, roles, cost, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/ext-role/quote`, { username, roles, cost })
}

function acceptExternalRole(clusterName, username, roles, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/ext-role/accept`, { username, roles })
}

function refuseExternalRole(clusterName, username, roles, reason, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/ext-role/refuse`, { username, roles, reason })
}

function endExternalRole(clusterName, username, roles, reason, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/ext-role/end`, { username, roles, reason })
}

function addClusterShard(clusterName, shardClusterName, formdata, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/actions/add/${shardClusterName}`, formdata)
}

//#endregion User management APIs

function getClusterApps(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/topology/apps`)
}

// the database servers and proxies as apps derived from the cluster's config, read-only
function getClusterDerivedApps(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/topology/derived-apps`)
}

//#region App management APIs
function provisionApp(clusterName, appId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/apps/${appId}/actions/provision`)
}

function unprovisionApp(clusterName, appId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/apps/${appId}/actions/unprovision`)
}

function updateRoutesApp(clusterName, appId, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/apps/${appId}/actions/update-routes`)
}

function updateOpenSVCConfigApp(clusterName, appId, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/apps/${appId}/actions/update-opensvc-config`)
}

function startApp(clusterName, appId, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/apps/${appId}/actions/start`)
}

function stopApp(clusterName, appId, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/apps/${appId}/actions/stop`)
}

function abortApp(clusterName, appId, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/apps/${appId}/actions/abort`)
}

function clearApp(clusterName, appId, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/apps/${appId}/actions/clear`)
}

function restartApp(clusterName, appId, rid, baseURL) {
  const params = rid ? { rid } : {}
  return getApi(baseURL).post(`clusters/${clusterName}/apps/${appId}/actions/restart`, null, { params })
}

function getAppService(clusterName, serviceName, appId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/apps/${appId}/${serviceName}`)
}

function resolveTemplateVariables(clusterName, appId, rawValue, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/apps/${appId}/resolve-template`, { data: rawValue })
}

function addDeployment(clusterName, appId, deployment, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/apps/${appId}/deployment/add`, deployment)
}

function dropDeployment(clusterName, appId, deployName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/apps/${appId}/deployment/drop/${deployName}`)
}

function deploymentFieldChange(clusterName, appId, field, index, key, value, baseURL) {
  return getApi(baseURL).post(
    `clusters/${clusterName}/apps/${appId}/deployment/${field}/index/${index}/${key}/modify`,
    { value }
  )
}
function deploymentFieldIndexAdd(clusterName, appId, field, value, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/apps/${appId}/deployment/${field}/add`, value)
}
function deploymentFieldIndexDrop(clusterName, appId, field, index, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/apps/${appId}/deployment/${field}/index/${index}/drop`)
}

function storageFieldChange(clusterName, appId, field, index, key, value, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/apps/${appId}/storages/${field}/index/${index}/${key}/modify`, {
    value
  })
}
function storageFieldIndexAdd(clusterName, appId, field, value, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/apps/${appId}/storages/${field}/add`, value)
}
function storageFieldIndexDrop(clusterName, appId, field, index, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/apps/${appId}/storages/${field}/index/${index}/drop`)
}
//#endregion App management APIs

function connectDockerRegistry(clusterName, dockerRegistry = {}, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/actions/docker/actions/registry-connect`, { ...dockerRegistry })
}

function getClusterPlugins(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/plugins`)
}

// Restic functions
function purgeResticSnapshot(clusterName, snapshotId, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/restic/purge/${snapshotId}`)
}

function purgeResticByPolicy(clusterName, baseURL, options = {}) {
  const params = new URLSearchParams()
  if (options.dryRun) {
    params.set('dry_run', '1')
  }
  const query = params.toString()
  const suffix = query ? `?${query}` : ''
  return getApi(baseURL).get(`clusters/${clusterName}/restic/purge/policy${suffix}`)
}

function getResticQueue(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/restic/task-queue`)
}

function getResticCurrentTask(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/restic/task-current`)
}

function resticQueueResume(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/restic/task-queue/resume`)
}

function resticQueuePause(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/restic/task-queue/pause`)
}

function resticQueueMove(clusterName, moveType, taskID, afterID, baseURL) {
  if (moveType == 'after') {
    return getApi(baseURL).get(`clusters/${clusterName}/restic/task-queue/move/${moveType}/${taskID}/${afterID}`)
  } else {
    return getApi(baseURL).get(`clusters/${clusterName}/restic/task-queue/move/${moveType}/${taskID}`)
  }
}

function resticQueueCancel(clusterName, taskID, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/restic/task-queue/cancel/${taskID}`)
}

function resticQueueReset(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/restic/task-queue/reset`)
}

function resticMountToggle(clusterName, action, options, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/actions/restic-mount-toggle`, {
    action,
    ...(options ? { options } : {})
  })
}

function getResticMountStatus(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/restic/mount-status`)
}

function resticInitRepo(clusterName, force, options, baseURL) {
  const endpoint = force
    ? `clusters/${clusterName}/restic/init/force`
    : `clusters/${clusterName}/restic/init`
  const payload = options?.allowEmptyPrefix
    ? { allow_empty_prefix: true }
    : undefined
  return getApi(baseURL).post(endpoint, payload)
}

function resticCheckConfig(clusterName, baseURL, skipFetch) {
  const qs = skipFetch ? '?skip_fetch=true' : ''
  return getApi(baseURL).post(`clusters/${clusterName}/restic/check-config${qs}`)
}

function resticCopyRepo(clusterName, payload, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/restic/copy`, payload)
}

function resticWipeRepo(clusterName, payload, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/restic/wipe`, payload)
}

// the indexes of an analytic child's denormalize mode (CDC_CORE.md "Denormalize")
// the S3 CDC stream ends of a cluster, read only (#2473)
function getReplicationPluginStream(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/replication-plugin-stream`)
}

function getReplicationPluginIndexList(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/replication-plugin-index-list`)
}

function putReplicationPluginIndex(clusterName, index, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/replication-plugin-index-actions/put`, index)
}

function removeReplicationPluginIndex(clusterName, indexName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/replication-plugin-index-actions/remove/${encodeURIComponent(indexName)}`)
}

// the CDC feed of a source of another engine (CDC_SOURCES.md)
// the S3 stream of this cluster's feed (all, or an index) restarted from zero (CDC_S3_STREAM.md)
function rotateSpiderLinks(clusterName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/replication-plugin-actions/rotate-spider-links`)
}

function resetReplicationStream(clusterName, streamName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/replication-plugin-actions/reset-stream/${encodeURIComponent(streamName)}`)
}
// an action on the other side of a CDC link, sent to its replication-manager as the user's own
// Cloud18 identity (MONITOR_PLUGIN.md, monitor_cdc)
function cdcLinkAction(clusterName, linkId, action, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/cdc-links/${encodeURIComponent(linkId)}/actions/${action}`)
}
function reinitReplicationPlugin(clusterName, pluginName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/replication-plugin-actions/reinit/${encodeURIComponent(pluginName)}`)
}

function dropReplicationFeedSourceObjects(clusterName, pluginName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/replication-plugin-actions/drop-source-objects/${encodeURIComponent(pluginName)}`)
}

// credential store entries, the vault entries (#2227): secrets go in through add and edit and
// never come back (secretsSet)
function getSecretKvList(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/secret-kv-list`)
}

function putSecretKv(clusterName, spec, isEdit, baseURL) {
  const path = isEdit ? `edit/${encodeURIComponent(spec.name)}` : 'add'
  return getApi(baseURL).post(`clusters/${clusterName}/secret-kv-actions/${path}`, spec)
}

function switchSecretKv(clusterName, entryName, enabled, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/secret-kv-actions/${enabled ? 'enable' : 'disable'}/${encodeURIComponent(entryName)}`)
}

function removeSecretKv(clusterName, entryName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/secret-kv-actions/remove/${encodeURIComponent(entryName)}`)
}

// the past versions of one secret go from the version store; the instance's sysops only
function pruneSecretHistory(clusterName, secretKey, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/secret-kv-actions/prune-history/${encodeURIComponent(secretKey)}`)
}

// archive list (#2091): secrets go in through add and edit and never come back
function getArchiveList(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/archive-list`)
}

function getArchiveOffers(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/archive-offers`)
}

function addArchive(clusterName, spec, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/archive-actions/add`, spec)
}

function editArchive(clusterName, archiveName, spec, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/archive-actions/edit/${encodeURIComponent(archiveName)}`, spec)
}

function renameArchive(clusterName, archiveName, newName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/archive-actions/rename/${encodeURIComponent(archiveName)}/${encodeURIComponent(newName)}`)
}

// the snapshots of an archive plugin's archive, newest first (#2091)
function getArchiveSnapshots(clusterName, archiveName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/archive-snapshots/${encodeURIComponent(archiveName)}`)
}

// deletes one snapshot of an archive plugin's archive (#2091)
function forgetArchiveSnapshot(clusterName, archiveName, snapshotId, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/archive-actions/forget/${encodeURIComponent(archiveName)}/${encodeURIComponent(snapshotId)}`)
}

// puts a server's backup directory back as it was in a snapshot of the attached archive (#2091)
function snapbackArchive(clusterName, snapshotId, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/archive-actions/snapback/${encodeURIComponent(snapshotId)}`)
}

// keeps a backup directory as a snapback left it, its backups unlocked (#2091)
function releaseSnapback(clusterName, serverName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/archive-actions/snapback-release/${encodeURIComponent(serverName)}`)
}

function attachArchive(clusterName, archiveName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/archive-actions/attach/${encodeURIComponent(archiveName)}`)
}

function detachArchive(clusterName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/archive-actions/detach`)
}

function removeArchive(clusterName, archiveName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/archive-actions/remove/${encodeURIComponent(archiveName)}`)
}

function sizeArchive(clusterName, archiveName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/archive-actions/size/${encodeURIComponent(archiveName)}`)
}

// takes out of the backup catalogue the snapshots gone from an archive (WARN0260, #2091)
function dropMissingCatalogueSnapshots(clusterName, archiveName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/archive-actions/drop-missing-snapshots/${encodeURIComponent(archiveName)}`)
}

// rebuilds the backup catalogue from an archive's snapshots, all readable archives with none (#2091)
function rebuildBackupCatalogue(clusterName, archiveName, baseURL) {
  const path = archiveName ? `/${encodeURIComponent(archiveName)}` : ''
  return getApi(baseURL).post(`clusters/${clusterName}/archive-actions/rebuild-catalogue${path}`)
}

function resticCreateBucket(clusterName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/restic/create-bucket`)
}

function fixSecState(clusterName, errKey, baseURL, tag) {
  const url = `clusters/${clusterName}/security/fix-state/${encodeURIComponent(errKey)}`
  return getApi(baseURL).post(tag ? `${url}?tag=${encodeURIComponent(tag)}` : url)
}

function switchClusterSetting(settingURL, baseURL) {
  return getApi(baseURL).get(settingURL)
}

// a remediation of type server_action: the relative API path of a server action (#2022)
function runServerAction(actionURL, baseURL) {
  return getApi(baseURL).post(actionURL)
}

//#region S3 provider CRUD APIs
function addS3Provider(clusterName, payload, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/s3providers/add`, payload)
}

function modifyS3Provider(clusterName, name, payload, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/s3providers/${encodeURIComponent(name)}/modify`, payload)
}

function dropS3Provider(clusterName, name, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/s3providers/${encodeURIComponent(name)}/drop`)
}

function getS3ProviderReferences(clusterName, providerName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/s3providers/${encodeURIComponent(providerName)}/references`)
}

function syncS3ProviderPreview(clusterName, providerName, targets, baseURL) {
  return getApi(baseURL).post(
    `clusters/${clusterName}/s3providers/${encodeURIComponent(providerName)}/sync/preview`,
    { targets }
  )
}

function syncS3ProviderApply(clusterName, providerName, targets, revisionToken, baseURL) {
  return getApi(baseURL).post(
    `clusters/${clusterName}/s3providers/${encodeURIComponent(providerName)}/sync/apply`,
    { targets, revisionToken }
  )
}
//#endregion S3 provider CRUD APIs


// Utility functions
