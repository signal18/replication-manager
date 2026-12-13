// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"os"
	"strings"

	"github.com/signal18/replication-manager/config"
)

func (cluster *Cluster) SwitchSwitchoverLockUserOnFreeze() {
	cluster.Conf.SwitchLockUserOnFreeze = !cluster.Conf.SwitchLockUserOnFreeze
}

func (cluster *Cluster) SwitchForceSlaveNoGtid() {
	cluster.Conf.ForceSlaveNoGtid = !cluster.Conf.ForceSlaveNoGtid
}

func (cluster *Cluster) SwitchDBDynamicConfig() error {
	return cluster.SetProvDBApplyDynamicConfig(!cluster.Conf.ProvDBApplyDynamicConfig)
}

// SetProvDBApplyDynamicConfig sets prov-db-apply-dynamic-config; the columnstore topology
// refuses it (ErrColumnstoreNoDynamic).
func (cluster *Cluster) SetProvDBApplyDynamicConfig(on bool) error {
	if on && cluster.HasConfigTopoColumnstore() {
		return fmt.Errorf("prov-db-apply-dynamic-config: %w", ErrColumnstoreNoDynamic)
	}
	cluster.Conf.ProvDBApplyDynamicConfig = on
	return nil
}

func (cluster *Cluster) SwitchMonitoringPause() {
	cluster.Conf.MonitorPause = !cluster.Conf.MonitorPause
}

func (cluster *Cluster) SwitchDBApplyDynamicConfig() error {
	return cluster.SetProvDBApplyDynamicConfig(!cluster.Conf.ProvDBApplyDynamicConfig)
}

func (cluster *Cluster) SwitchForceSlaveReadOnly() {
	cluster.Conf.ForceSlaveReadOnly = !cluster.Conf.ForceSlaveReadOnly
}

func (cluster *Cluster) SwitchForceBinlogRow() {
	cluster.Conf.ForceBinlogRow = !cluster.Conf.ForceBinlogRow
}

func (cluster *Cluster) SwitchForceSlaveSemisync() {
	cluster.Conf.ForceSlaveSemisync = !cluster.Conf.ForceSlaveSemisync
}

func (cluster *Cluster) SwitchCheckFalsePositiveHeartbeat() {
	cluster.Conf.CheckFalsePositiveHeartbeat = !cluster.Conf.CheckFalsePositiveHeartbeat
}

func (cluster *Cluster) SwitchForceSlaveHeartbeat() {
	cluster.Conf.ForceSlaveHeartbeat = !cluster.Conf.ForceSlaveHeartbeat
}

func (cluster *Cluster) SwitchForceSlaveGtid() {
	cluster.Conf.ForceSlaveGtid = !cluster.Conf.ForceSlaveGtid
}

func (cluster *Cluster) SwitchForceSlaveGtidStrict() {
	cluster.Conf.ForceSlaveGtidStrict = !cluster.Conf.ForceSlaveGtidStrict
}

func (cluster *Cluster) SwitchForceSlaveModeStrict() {
	cluster.Conf.ForceSlaveStrict = !cluster.Conf.ForceSlaveStrict
	if cluster.Conf.ForceSlaveStrict {
		cluster.Conf.ForceSlaveIdempotent = !cluster.Conf.ForceSlaveStrict
	}
}

func (cluster *Cluster) SwitchForceSlaveModeIdempotent() {
	cluster.Conf.ForceSlaveIdempotent = !cluster.Conf.ForceSlaveIdempotent
	if cluster.Conf.ForceSlaveIdempotent {
		cluster.Conf.ForceSlaveStrict = !cluster.Conf.ForceSlaveIdempotent
	}
}

func (cluster *Cluster) SwitchForceSlaveParallelModeSerialized() {
	if strings.ToUpper(cluster.Conf.ForceSlaveParallelMode) != "SERIALIZED" {
		cluster.Conf.ForceSlaveParallelMode = "SERIALIZED"
	} else {
		cluster.Conf.ForceSlaveParallelMode = ""
	}
}

func (cluster *Cluster) SwitchForceSlaveParallelModeMinimal() {
	if strings.ToUpper(cluster.Conf.ForceSlaveParallelMode) != "MINIMAL" {
		cluster.Conf.ForceSlaveParallelMode = "MINIMAL"
	} else {
		cluster.Conf.ForceSlaveParallelMode = ""
	}
}

func (cluster *Cluster) SwitchForceSlaveParallelModeConservative() {
	if strings.ToUpper(cluster.Conf.ForceSlaveParallelMode) != "CONSERVATIVE" {
		cluster.Conf.ForceSlaveParallelMode = "CONSERVATIVE"
	} else {
		cluster.Conf.ForceSlaveParallelMode = ""
	}
}

func (cluster *Cluster) SwitchForceSlaveParallelModeOptimistic() {
	if strings.ToUpper(cluster.Conf.ForceSlaveParallelMode) != "OPTIMISTIC" {
		cluster.Conf.ForceSlaveParallelMode = "OPTIMISTIC"
	} else {
		cluster.Conf.ForceSlaveParallelMode = ""
	}
}

func (cluster *Cluster) SwitchForceSlaveParallelModeAggressive() {
	if strings.ToUpper(cluster.Conf.ForceSlaveParallelMode) != "AGGRESSIVE" {
		cluster.Conf.ForceSlaveParallelMode = "AGGRESSIVE"
	} else {
		cluster.Conf.ForceSlaveParallelMode = ""
	}
}

func (cluster *Cluster) SwitchForceBinlogCompress() {
	cluster.Conf.ForceBinlogCompress = !cluster.Conf.ForceBinlogCompress
}

func (cluster *Cluster) SwitchForceBinlogAnnotate() {
	cluster.Conf.ForceBinlogAnnotate = !cluster.Conf.ForceBinlogAnnotate
}

func (cluster *Cluster) SwitchForceBinlogSlowqueries() {
	cluster.Conf.ForceBinlogSlowqueries = !cluster.Conf.ForceBinlogSlowqueries
}

func (cluster *Cluster) SwitchServerMaintenance(serverid uint64) {
	server := cluster.GetServerFromId(serverid)
	server.SwitchMaintenance()
	cluster.SetProxyServerMaintenance(server.ServerID)
}
func (cluster *Cluster) SwitchProvNetCNI() {
	cluster.Conf.ProvNetCNI = !cluster.Conf.ProvNetCNI
}
func (cluster *Cluster) SwitchProvDockerDaemonPrivate() {
	cluster.Conf.ProvDockerDaemonPrivate = !cluster.Conf.ProvDockerDaemonPrivate
}

// SwitchBackupRestic toggles the legacy backup-restic flag, mapping the
// resulting (backup-restic, backup-restic-aws) combination to its canonical
// backup-archive-mode and applying it via SetBackupArchiveMode so the two
// representations never drift out of sync.
func (cluster *Cluster) SwitchBackupRestic() {
	newBackupRestic := !cluster.Conf.BackupRestic
	mode := cluster.Conf.DeriveBackupArchiveModeFromFlags(newBackupRestic, cluster.Conf.BackupResticAws)
	if err := cluster.SetBackupArchiveMode(mode); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Failed to switch backup-restic to mode %s: %s", mode, err)
	}
}

// SwitchBackupResticAws toggles the legacy backup-restic-aws flag, mapping the
// resulting (backup-restic, backup-restic-aws) combination to its canonical
// backup-archive-mode and applying it via SetBackupArchiveMode so the two
// representations never drift out of sync.
func (cluster *Cluster) SwitchBackupResticAws() {
	newBackupResticAws := !cluster.Conf.BackupResticAws
	mode := cluster.Conf.DeriveBackupArchiveModeFromFlags(cluster.Conf.BackupRestic, newBackupResticAws)
	if err := cluster.SetBackupArchiveMode(mode); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Failed to switch backup-restic-aws to mode %s: %s", mode, err)
	}
}

// SetBackupArchiveMode sets the canonical backup-archive-mode (none, restic-local,
// restic-aws, restic-sftp), deriving backup-restic / backup-restic-aws, and
// applies the same side effects as toggling those legacy switches.
func (cluster *Cluster) SetBackupArchiveMode(mode string) error {
	// over the archive list (#2077): connects, disconnects or changes the plugin of the
	// connected archive
	if err := cluster.Conf.ApplyArchiveMode(mode); err != nil {
		return err
	}
	return cluster.reloadArchive()
}

// SetBackupArchiveName connects the cluster to another archive of its list ("" for none,
// #2077): the backups go to it and its snapshots are listed.
func (cluster *Cluster) SetBackupArchiveName(name string) error {
	if name != "" {
		for _, a := range cluster.Conf.Archives {
			if a.Name == name {
				if err := cluster.Conf.ArchivePluginAllowed(a.Plugin); err != nil {
					return err
				}
			}
		}
	}
	// the archive left keeps its size as last read: nothing writes to it while detached
	detached := cluster.Conf.AttachedArchive()
	size := cluster.attachedArchiveSize()
	if err := cluster.Conf.SwitchArchive(name); err != nil {
		return err
	}
	if detached != "" && detached != name && size != nil {
		cluster.setArchiveSize(detached, size)
	}
	err := cluster.reloadArchive()
	// the snapshots of a cluster that had no archive list are glued to the first one
	go cluster.glueCatalogue()
	return err
}

func (cluster *Cluster) reloadArchive() error {
	// the restic password and S3 secret are the connected archive's (#2088)
	cluster.CredentialChain().Refresh()
	cluster.CheckResticInstallation()
	if cluster.ResticManager == nil {
		cluster.StartResticManager()
	} else {
		// Repository backend/path may have changed, drop the stale snapshot
		// list and stats until the next fetch against the new repository.
		cluster.ResticManager.ClearSnapshotList()
	}
	return cluster.ReloadResticEnv()
}

func (cluster *Cluster) SwitchBackupBinlogs() {
	cluster.Conf.BackupBinlogs = !cluster.Conf.BackupBinlogs
	if cluster.Conf.BackupBinlogs {
		for _, sv := range cluster.GetServers() {
			go sv.CheckBinaryLogs(true)
		}
	}
	// the PostgreSQL servers read it at start (PG_WAL_ARCHIVE): the key follows, the
	// rolling restart applies it
	for _, sv := range cluster.GetServers() {
		if sv.IsPostgreSQLHost() {
			go sv.postgresRefreshWalArchiveKey()
		}
	}
}

func (cluster *Cluster) SwitchCompressBackups() {
	cluster.Conf.CompressBackups = !cluster.Conf.CompressBackups
}

func (cluster *Cluster) SwitchInteractive() {
	if cluster.Conf.Interactive {
		cluster.Conf.Interactive = false
		cluster.Conf.FailMode = "automatic"
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Failover monitor switched to automatic mode")
	} else {
		cluster.Conf.Interactive = true
		cluster.Conf.FailMode = "manual"
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Failover monitor switched to manual mode")
	}
}

func (cluster *Cluster) SwitchReadOnly() {
	cluster.Conf.ReadOnly = !cluster.Conf.ReadOnly
	cluster.Configurator.Init(*cluster.Conf, cluster.Logrus)
}

func (cluster *Cluster) SwitchRplChecks() {
	cluster.Conf.RplChecks = !cluster.Conf.RplChecks
}

func (cluster *Cluster) SwitchCleanAll() {
	cluster.CleanAll = !cluster.CleanAll
}

func (cluster *Cluster) SwitchFailSync() {
	cluster.Conf.FailSync = !cluster.Conf.FailSync
}

func (cluster *Cluster) SwitchFailoverDivergentData() {
	cluster.Conf.FailoverDivergentData = !cluster.Conf.FailoverDivergentData
}

func (cluster *Cluster) SwitchSwitchoverSync() {
	cluster.Conf.SwitchSync = !cluster.Conf.SwitchSync
}

func (cluster *Cluster) SwitchVerbosity() {

	// if cluster.GetLogLevel() > 0 {
	// 	cluster.SetLogLevel(0)

	// } else {
	// 	cluster.SetLogLevel(4)
	// }

	cluster.Conf.Verbose = !cluster.Conf.Verbose
}

func (cluster *Cluster) SwitchRejoin() {
	cluster.Conf.Autorejoin = !cluster.Conf.Autorejoin
}

func (cluster *Cluster) SwitchAutoseed() {
	cluster.Conf.Autoseed = !cluster.Conf.Autoseed
}

func (cluster *Cluster) SwitchRejoinDump() {
	cluster.Conf.AutorejoinMysqldump = !cluster.Conf.AutorejoinMysqldump
}

// SwitchRejoinDivergedSlaveReseed toggles autorejoin-diverged-slave-reseed (#2556).
func (cluster *Cluster) SwitchRejoinDivergedSlaveReseed() {
	cluster.Conf.AutorejoinDivergedSlaveReseed = !cluster.Conf.AutorejoinDivergedSlaveReseed
}
func (cluster *Cluster) SwitchRejoinLogicalBackup() {
	cluster.Conf.AutorejoinLogicalBackup = !cluster.Conf.AutorejoinLogicalBackup
}
func (cluster *Cluster) SwitchRejoinPhysicalBackup() {
	cluster.Conf.AutorejoinPhysicalBackup = !cluster.Conf.AutorejoinPhysicalBackup
}
func (cluster *Cluster) SwitchRejoinBackupBinlog() {
	cluster.Conf.AutorejoinBackupBinlog = !cluster.Conf.AutorejoinBackupBinlog
}
func (cluster *Cluster) SwitchRejoinForceRestore() {
	out := "N"
	cluster.Conf.AutorejoinForceRestore = !cluster.Conf.AutorejoinForceRestore
	if cluster.Conf.AutorejoinForceRestore {
		out = "Y"
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Autorejoin active: %s", out)
}
func (cluster *Cluster) SwitchRejoinSemisync() {
	cluster.Conf.AutorejoinSemisync = !cluster.Conf.AutorejoinSemisync
}
func (cluster *Cluster) SwitchRejoinFlashback() {
	cluster.Conf.AutorejoinFlashback = !cluster.Conf.AutorejoinFlashback
}
func (cluster *Cluster) SwitchRejoinAsyncFlashbackDropBinlog() {
	cluster.Conf.AutorejoinAsyncFlashbackDropBinlog = !cluster.Conf.AutorejoinAsyncFlashbackDropBinlog
}

func (cluster *Cluster) SwitchRejoinPseudoGTID() {
	cluster.Conf.AutorejoinSlavePositionalHeartbeat = !cluster.Conf.AutorejoinSlavePositionalHeartbeat
}

func (cluster *Cluster) SwitchCheckReplicationFilters() {
	cluster.Conf.CheckReplFilter = !cluster.Conf.CheckReplFilter
}

func (cluster *Cluster) SwitchFailoverRestartUnsafe() {
	cluster.Conf.FailRestartUnsafe = !cluster.Conf.FailRestartUnsafe
}

func (cluster *Cluster) SwitchFailoverEventScheduler() {
	cluster.Conf.FailEventScheduler = !cluster.Conf.FailEventScheduler
}

func (cluster *Cluster) SwitchRejoinZFSFlashback() {
	cluster.Conf.AutorejoinZFSFlashback = !cluster.Conf.AutorejoinZFSFlashback
}

func (cluster *Cluster) SwitchBackup() {
	cluster.Conf.Backup = !cluster.Conf.Backup
}

func (cluster *Cluster) SwitchSchedulerBackupLogical() {
	cluster.Conf.SchedulerBackupLogical = !cluster.Conf.SchedulerBackupLogical
	cluster.SetSchedulerBackupLogical()
}

func (cluster *Cluster) SwitchSchedulerBackupPhysical() {
	cluster.Conf.SchedulerBackupPhysical = !cluster.Conf.SchedulerBackupPhysical
	cluster.SetSchedulerBackupPhysical()
}

func (cluster *Cluster) SwitchSchedulerDbJobsSsh() {
	cluster.Conf.SchedulerJobsSSH = !cluster.Conf.SchedulerJobsSSH
	cluster.SetSchedulerDbJobsSsh()
}

func (cluster *Cluster) SwitchSchedulerDatabaseLogs() {
	cluster.Conf.SchedulerDatabaseLogs = !cluster.Conf.SchedulerDatabaseLogs
	cluster.SetSchedulerBackupLogs()
}
func (cluster *Cluster) SwitchSchedulerDatabaseLogsTableRotate() {
	cluster.Conf.SchedulerDatabaseLogsTableRotate = !cluster.Conf.SchedulerDatabaseLogsTableRotate
	cluster.SetSchedulerLogsTableRotate()
}

func (cluster *Cluster) SwitchSchedulerDatabaseOptimize() {
	cluster.Conf.SchedulerDatabaseOptimize = !cluster.Conf.SchedulerDatabaseOptimize
	cluster.SetSchedulerOptimize()
}

func (cluster *Cluster) SwitchSchedulerDatabaseAnalyze() {
	cluster.Conf.SchedulerDatabaseAnalyze = !cluster.Conf.SchedulerDatabaseAnalyze
	cluster.SetSchedulerAnalyze()
}

func (cluster *Cluster) SwitchSwitchLowerRelease() {
	cluster.Conf.SwitchLowerRelease = !cluster.Conf.SwitchLowerRelease
}

func (cluster *Cluster) SwitchSchedulerRollingRestart() {
	cluster.Conf.SchedulerRollingRestart = !cluster.Conf.SchedulerRollingRestart
	cluster.SetSchedulerRollingRestart()
}

func (cluster *Cluster) SwitchSchedulerRollingReprov() {
	cluster.Conf.SchedulerRollingReprov = !cluster.Conf.SchedulerRollingReprov
	cluster.SetSchedulerRollingReprov()
}

// SwitchSchedulerRotatePasswords turns the scheduled rotation on or off (#2269); off, a skipped
// run's state closes.
func (cluster *Cluster) SwitchSchedulerRotatePasswords() {
	cluster.Conf.SchedulerRotatePasswords = !cluster.Conf.SchedulerRotatePasswords
	if !cluster.Conf.SchedulerRotatePasswords {
		cluster.setScheduledRotationSkipped("")
	}
	cluster.SetSchedulerRotatePasswords()
}

func (cluster *Cluster) SwitchSchedulerAlertDisable() {
	cluster.Conf.SchedulerAlertDisable = !cluster.Conf.SchedulerAlertDisable
	cluster.SetSchedulerAlertDisable()
}

func (cluster *Cluster) SwitchMonitoringSchemaScheduler() {
	cluster.Conf.MonitorSchemaScheduler = !cluster.Conf.MonitorSchemaScheduler
	cluster.SetSchedulerMonitorSchema()
}

func (cluster *Cluster) SwitchMonitoringChecksumScheduler() {
	cluster.Conf.MonitorChecksumScheduler = !cluster.Conf.MonitorChecksumScheduler
	cluster.SetSchedulerMonitorChecksum()
}

func (cluster *Cluster) SwitchGraphiteEmbedded() {
	cluster.Conf.GraphiteEmbedded = !cluster.Conf.GraphiteEmbedded
}

// SwitchMonitorAppProduct turns the product monitor plugins of the apps on or off (T14): off, an
// app whose app-monitor-mode names a product is probed on its port.
// SwitchProvAppIPv6Forward: the IPv6 forward sidecar of the apps (app-ipv6-forward-ports),
// applied at each app's next reprovision.
func (cluster *Cluster) SwitchProvAppIPv6Forward() {
	cluster.Conf.ProvAppIPv6Forward = !cluster.Conf.ProvAppIPv6Forward
}

func (cluster *Cluster) SwitchMonitorAppProduct() {
	cluster.Conf.MonitorAppProduct = !cluster.Conf.MonitorAppProduct
}

func (cluster *Cluster) SwitchGraphiteMetrics() {
	cluster.Conf.GraphiteMetrics = !cluster.Conf.GraphiteMetrics
}

func (cluster *Cluster) SwitchGraphiteWhitelist() {
	cluster.Conf.GraphiteWhitelist = !cluster.Conf.GraphiteWhitelist
}

func (cluster *Cluster) SwitchGraphiteBlacklist() {
	cluster.Conf.GraphiteBlacklist = !cluster.Conf.GraphiteBlacklist
}

func (cluster *Cluster) SwitchMonitorPFSMutex() {
	cluster.SetMonitorPFSMutex(!cluster.Conf.MonitorPFSMutex)
}

func (cluster *Cluster) SwitchMonitorPFSLatch() {
	cluster.SetMonitorPFSLatch(!cluster.Conf.MonitorPFSLatch)
}

func (cluster *Cluster) SwitchMonitorPFSMemory() {
	cluster.SetMonitorPFSMemory(!cluster.Conf.MonitorPFSMemory)
}

func (cluster *Cluster) SwitchMonitorPFSInstruments() {
	cluster.Conf.MonitorPFSInstruments = !cluster.Conf.MonitorPFSInstruments
}

func (cluster *Cluster) SwitchMonitorPFSQueries() {
	cluster.Conf.MonitorPFSQueries = !cluster.Conf.MonitorPFSQueries
}

func (cluster *Cluster) SwitchMonitorPFSQueriesExplain() {
	cluster.Conf.MonitorPFSQueriesExplain = !cluster.Conf.MonitorPFSQueriesExplain
}

func (cluster *Cluster) SwitchFailoverLowerRelease() {
	cluster.Conf.SwitchLowerRelease = !cluster.Conf.SwitchLowerRelease
}

func (cluster *Cluster) SwitchFailoverEventStatus() {
	cluster.Conf.FailEventStatus = !cluster.Conf.FailEventStatus
}

func (cluster *Cluster) SwitchProxyServersBackendCompression() {
	cluster.Conf.PRXServersBackendCompression = !cluster.Conf.PRXServersBackendCompression
}

func (cluster *Cluster) SwitchProxyServersReadOnMaster() {
	cluster.Conf.PRXServersReadOnMaster = !cluster.Conf.PRXServersReadOnMaster
	cluster.Configurator.Init(*cluster.Conf, cluster.Logrus)
	cluster.PushMaxscaleReadOnMaster()
}

func (cluster *Cluster) SwitchProxyServersReadOnMasterNoSlave() {
	cluster.Conf.PRXServersReadOnMasterNoSlave = !cluster.Conf.PRXServersReadOnMasterNoSlave
	cluster.Configurator.Init(*cluster.Conf, cluster.Logrus)
	cluster.PushMaxscaleReadOnMaster()
}

func (cluster *Cluster) SwitchProxySQL() {
	cluster.Conf.ProxysqlOn = !cluster.Conf.ProxysqlOn
}

func (cluster *Cluster) SwitchMdbsProxy() {
	cluster.Conf.MdbsProxyOn = !cluster.Conf.MdbsProxyOn
}

func (cluster *Cluster) SwitchHaProxy() {
	cluster.Conf.HaproxyOn = !cluster.Conf.HaproxyOn
}

func (cluster *Cluster) SwitchHaproxyAPIBootstrapServers() {
	cluster.Conf.HaproxyAPIBootstrapServers = !cluster.Conf.HaproxyAPIBootstrapServers
	cluster.SetProxiesReprovCookie()
}
func (cluster *Cluster) SwitchMaxscaleProxy() {
	cluster.Conf.MxsOn = !cluster.Conf.MxsOn
}

func (cluster *Cluster) SwitchMaxscaleRestApi() {
	cluster.Conf.MxsRestApi = !cluster.Conf.MxsRestApi
}

func (cluster *Cluster) SwitchMaxscaleDisableMonitor() {
	cluster.Conf.MxsDisableMonitor = !cluster.Conf.MxsDisableMonitor
}

func (cluster *Cluster) SwitchMaxscaleServerMatchPort() {
	cluster.Conf.MxsServerMatchPort = !cluster.Conf.MxsServerMatchPort
}

func (cluster *Cluster) SwitchMaxscaleBinlog() {
	cluster.Conf.MxsBinlogOn = !cluster.Conf.MxsBinlogOn
}

func (cluster *Cluster) SwitchFailoverFalsePositiveMaxscale() {
	cluster.Conf.CheckFalsePositiveMaxscale = !cluster.Conf.CheckFalsePositiveMaxscale
}

func (cluster *Cluster) SwitchMyProxy() {
	cluster.Conf.MyproxyOn = !cluster.Conf.MyproxyOn
}

func (cluster *Cluster) SwitchProxysqlBootstrap() {
	cluster.Conf.ProxysqlBootstrap = !cluster.Conf.ProxysqlBootstrap
}

func (cluster *Cluster) SwitchProxysqlCopyGrants() {
	cluster.Conf.ProxysqlCopyGrants = !cluster.Conf.ProxysqlCopyGrants
}

func (cluster *Cluster) SwitchProxysqlBootstrapVariables() {
	cluster.Conf.ProxysqlBootstrapVariables = !cluster.Conf.ProxysqlBootstrapVariables
}

func (cluster *Cluster) SwitchProxysqlBootstrapServers() {
	cluster.Conf.ProxysqlBootstrap = !cluster.Conf.ProxysqlBootstrap
}
func (cluster *Cluster) SwitchProxysqlBootstrapHostgroups() {
	cluster.Conf.ProxysqlBootstrapHG = !cluster.Conf.ProxysqlBootstrapHG
}
func (cluster *Cluster) SwitchProxysqlBootstrapQueryRules() {
	cluster.Conf.ProxysqlBootstrapQueryRules = !cluster.Conf.ProxysqlBootstrapQueryRules
}

func (cluster *Cluster) SwitchMonitoringSaveConfig() {
	cluster.Conf.ConfRewrite = !cluster.Conf.ConfRewrite
	if !cluster.Conf.ConfRewrite {
		os.Remove(cluster.Conf.WorkingDir + "/" + cluster.Name + "/config.toml")
	}
}
func (cluster *Cluster) SwitchMonitoringSchemaChange() {
	cluster.Conf.MonitorSchemaChange = !cluster.Conf.MonitorSchemaChange
}

func (cluster *Cluster) SwitchMonitoringSchemaColumns() {
	cluster.Conf.MonitorSchemaColumns = !cluster.Conf.MonitorSchemaColumns
}

func (cluster *Cluster) SwitchMonitoringSchemaIndexes() {
	cluster.Conf.MonitorSchemaIndexes = !cluster.Conf.MonitorSchemaIndexes
}

func (cluster *Cluster) SwitchMonitoringSchemaEvents() {
	cluster.Conf.MonitorSchemaEvents = !cluster.Conf.MonitorSchemaEvents
}

func (cluster *Cluster) SwitchMonitoringSchemaOnReplicas() {
	cluster.Conf.MonitorSchemaOnReplicas = !cluster.Conf.MonitorSchemaOnReplicas
}

func (cluster *Cluster) SwitchMonitoringCapture() {
	cluster.Conf.MonitorCapture = !cluster.Conf.MonitorCapture
	// delete cluster config
}

func (cluster *Cluster) SwitchMonitoringInnoDBStatus() {
	cluster.Conf.MonitorInnoDBStatus = !cluster.Conf.MonitorInnoDBStatus
}

func (cluster *Cluster) SwitchMonitoringVariableDiff() {
	cluster.Conf.MonitorVariableDiff = !cluster.Conf.MonitorVariableDiff
}

func (cluster *Cluster) SwitchMonitoringProcesslist() {
	cluster.Conf.MonitorProcessList = !cluster.Conf.MonitorProcessList
}

func (cluster *Cluster) SwitchMonitoringProcesslistTransactions() {
	cluster.Conf.MonitorProcessListTransactions = !cluster.Conf.MonitorProcessListTransactions
}

func (cluster *Cluster) SwitchMonitoringProcesslistInactive() {
	cluster.Conf.MonitorProcessListInactive = !cluster.Conf.MonitorProcessListInactive
}

func (cluster *Cluster) SwitchMonitoringProcesslistInformationSchema() {
	cluster.Conf.MonitorProcessListInformationSchema = !cluster.Conf.MonitorProcessListInformationSchema
}

// SwitchMonitorPFS toggles the master performance_schema monitoring flag at runtime.
// Previously monitoring-performance-schema had no live switch, so turning it off in the
// GUI never reached the running loop (the PFS digest capture kept firing). The monitor
// loop reads cluster.Conf.MonitorPFS live, so flipping it here takes effect next tick.
func (cluster *Cluster) SwitchMonitorPFS() {
	cluster.Conf.MonitorPFS = !cluster.Conf.MonitorPFS
}

func (cluster *Cluster) SwitchCloud18Shared() {
	if cluster.Conf.Cloud18 {
		cluster.Conf.Cloud18Shared = !cluster.Conf.Cloud18Shared
	}
	// An offer put on sale lends its plan above the floor; sold, it takes it back at once
	// (the ledger's sale reclaim, resource_ledger.go).
	if cluster.resources != nil {
		cluster.resources.SetForSale(cluster.Name, cluster.ForSaleFloor())
	}
}
func (cluster *Cluster) SwitchCloud18() {
	cluster.Conf.Cloud18 = !cluster.Conf.Cloud18
}

func (cluster *Cluster) SwitchMonitoringScheduler() {
	cluster.Conf.MonitorScheduler = !cluster.Conf.MonitorScheduler
	if !cluster.Conf.MonitorScheduler {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Stopping scheduler")
		cluster.scheduler.Stop()
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Starting scheduler")
		cluster.initScheduler()
	}
}

func (cluster *Cluster) SwitchAnalyzeUsePersistent() {
	cluster.Conf.AnalyzeUsePersistent = !cluster.Conf.AnalyzeUsePersistent
}

func (cluster *Cluster) SwitchMonitoringQueries() {
	cluster.Conf.MonitorQueries = !cluster.Conf.MonitorQueries
}

func (cluster *Cluster) SwitchTestMode() {
	cluster.Conf.Test = !cluster.Conf.Test
}

func (cluster *Cluster) SwitchTraffic() {
	cluster.SetTraffic(!cluster.GetTraffic())
}

func (cluster *Cluster) SwitchTrafficStaging() {
	cluster.SetTrafficStaging(!cluster.GetTrafficStaging())
}

func (cluster *Cluster) SwitchDelayStatCapture() {
	cluster.Conf.DelayStatCapture = !cluster.Conf.DelayStatCapture
	if !cluster.Conf.DelayStatCapture {
		cluster.Conf.FailoverCheckDelayStat = false
		cluster.Conf.PrintDelayStat = false
		cluster.Conf.PrintDelayStatHistory = false
	}
}

func (cluster *Cluster) SwitchPrintDelayStat() {
	cluster.Conf.PrintDelayStat = !cluster.Conf.PrintDelayStat
}

func (cluster *Cluster) SwitchPrintDelayStatHistory() {
	cluster.Conf.PrintDelayStatHistory = !cluster.Conf.PrintDelayStatHistory
}

func (cluster *Cluster) SwitchFailoverCheckDelayStat() {
	cluster.Conf.FailoverCheckDelayStat = !cluster.Conf.FailoverCheckDelayStat
}

func (cluster *Cluster) SwitchLogSQLInMonitoring() {
	if cluster.Conf.LogSQLInMonitoring {
		cluster.Conf.LogSQLLevel = 0
	} else {
		cluster.Conf.LogSQLLevel = 1
	}
	cluster.Conf.LogSQLInMonitoring = !cluster.Conf.LogSQLInMonitoring
}

func (cluster *Cluster) SwitchLogWriterElection() {
	if cluster.Conf.LogWriterElection {
		cluster.Conf.LogWriterElectionLevel = 0
	} else {
		cluster.Conf.LogWriterElectionLevel = 1
	}
	cluster.Conf.LogWriterElection = !cluster.Conf.LogWriterElection
}

func (cluster *Cluster) SwitchLogSST() {
	if cluster.Conf.LogSST {
		cluster.Conf.LogSSTLevel = 0
	} else {
		cluster.Conf.LogSSTLevel = 1
	}
	cluster.Conf.LogSST = !cluster.Conf.LogSST
}

func (cluster *Cluster) SwitchLogHeartbeat() {
	if cluster.Conf.LogHeartbeat {
		cluster.Conf.LogHeartbeatLevel = 0
	} else {
		cluster.Conf.LogHeartbeatLevel = 1
	}
	cluster.Conf.LogHeartbeat = !cluster.Conf.LogHeartbeat
}

func (cluster *Cluster) SwitchLogConfigLoad() {
	if cluster.Conf.LogConfigLoad {
		cluster.Conf.LogConfigLoadLevel = 0
	} else {
		cluster.Conf.LogConfigLoadLevel = 1
	}
	cluster.Conf.LogConfigLoad = !cluster.Conf.LogConfigLoad
}

func (cluster *Cluster) SwitchLogGit() {
	if cluster.Conf.LogGit {
		cluster.Conf.LogGitLevel = 0
	} else {
		cluster.Conf.LogGitLevel = 1
	}
	cluster.Conf.LogGit = !cluster.Conf.LogGit
}

func (cluster *Cluster) SwitchLogSupport() {
	if cluster.Conf.LogSupport {
		cluster.Conf.LogSupportLevel = 0
	} else {
		cluster.Conf.LogSupportLevel = 1
	}
	cluster.Conf.LogSupport = !cluster.Conf.LogSupport
}

func (cluster *Cluster) SwitchLogBackupStream() {
	if cluster.Conf.LogBackupStream {
		cluster.Conf.LogBackupStreamLevel = 0
	} else {
		cluster.Conf.LogBackupStreamLevel = 1
	}
	cluster.Conf.LogBackupStream = !cluster.Conf.LogBackupStream
}

func (cluster *Cluster) SwitchLogOrchestrator() {
	if cluster.Conf.LogOrchestrator {
		cluster.Conf.LogOrchestratorLevel = 0
	} else {
		cluster.Conf.LogOrchestratorLevel = 1
	}
	cluster.Conf.LogOrchestrator = !cluster.Conf.LogOrchestrator
}

func (cluster *Cluster) SwitchLogVault() {
	if cluster.Conf.LogVault {
		cluster.Conf.LogVaultLevel = 0
	} else {
		cluster.Conf.LogVaultLevel = 1
	}
	cluster.Conf.LogVault = !cluster.Conf.LogVault
}

func (cluster *Cluster) SwitchLogTopology() {
	if cluster.Conf.LogTopology {
		cluster.Conf.LogTopologyLevel = 0
	} else {
		cluster.Conf.LogTopologyLevel = 1
	}
	cluster.Conf.LogTopology = !cluster.Conf.LogTopology
}

func (cluster *Cluster) SwitchLogProxy() {
	if cluster.Conf.LogProxy {
		cluster.Conf.LogProxyLevel = 0
	} else {
		cluster.Conf.LogProxyLevel = 1
	}
	cluster.Conf.LogProxy = !cluster.Conf.LogProxy
}

func (cluster *Cluster) SwitchProxysqlDebug() {
	if cluster.Conf.ProxysqlDebug {
		cluster.Conf.ProxysqlLogLevel = 0
	} else {
		cluster.Conf.ProxysqlLogLevel = 1
	}
	cluster.Conf.ProxysqlDebug = !cluster.Conf.ProxysqlDebug
}

func (cluster *Cluster) SwitchHaproxyDebug() {
	if cluster.Conf.HaproxyDebug {
		cluster.Conf.HaproxyLogLevel = 0
	} else {
		cluster.Conf.HaproxyLogLevel = 1
	}
	cluster.Conf.HaproxyDebug = !cluster.Conf.HaproxyDebug
}

func (cluster *Cluster) SwitchProxyJanitorDebug() {
	if cluster.Conf.ProxyJanitorDebug {
		cluster.Conf.ProxyJanitorLogLevel = 0
	} else {
		cluster.Conf.ProxyJanitorLogLevel = 1
	}
	cluster.Conf.ProxyJanitorDebug = !cluster.Conf.ProxyJanitorDebug
}

func (cluster *Cluster) SwitchMxsDebug() {
	if cluster.Conf.MxsDebug {
		cluster.Conf.MxsLogLevel = 0
	} else {
		cluster.Conf.MxsLogLevel = 1
	}
	cluster.Conf.MxsDebug = !cluster.Conf.MxsDebug
}

func (cluster *Cluster) SwitchForceBinlogPurge() {
	cluster.Conf.ForceBinlogPurge = !cluster.Conf.ForceBinlogPurge
}

func (cluster *Cluster) SwitchForceBinlogPurgeOnRestore() {
	cluster.Conf.ForceBinlogPurgeOnRestore = !cluster.Conf.ForceBinlogPurgeOnRestore
}

func (cluster *Cluster) SwitchForceBinlogPurgeReplicas() {
	cluster.Conf.ForceBinlogPurgeReplicas = !cluster.Conf.ForceBinlogPurgeReplicas
}

func (cluster *Cluster) SwitchMultiMasterRingUnsafe() {
	cluster.Conf.MultiMasterRingUnsafe = !cluster.Conf.MultiMasterRingUnsafe
}

func (cluster *Cluster) SwitchMultiMasterConcurrentWrite() {
	cluster.Conf.MultiMasterConcurrentWrite = !cluster.Conf.MultiMasterConcurrentWrite
}

func (cluster *Cluster) SwitchDynamicTopology() {
	cluster.Conf.DynamicTopology = !cluster.Conf.DynamicTopology
}

func (cluster *Cluster) SwitchReplicationNoRelay() {
	cluster.Conf.ReplicationNoRelay = !cluster.Conf.ReplicationNoRelay
}

func (cluster *Cluster) SwitchForceWriteConfig() {
	cluster.Conf.ProvDBForceWriteConfig = !cluster.Conf.ProvDBForceWriteConfig

	if cluster.Conf.ProvDBForceWriteConfig {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Configurator force write config files activated. Will replace config files on next provision.")
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Configurator force write config files de-activated. Will create config files with suffix (.new) for conflicting files on next provision.")
	}
}

func (cluster *Cluster) SwitchBackupKeepUntilValid() {
	cluster.Conf.BackupKeepUntilValid = !cluster.Conf.BackupKeepUntilValid
}

// SwitchBackupStreaming turns the cluster's backups folder mount on or off; the mount
// follows at once (#2091)
func (cluster *Cluster) SwitchBackupStreaming() {
	cluster.Conf.BackupStreaming = !cluster.Conf.BackupStreaming
	go cluster.RefreshBackupMount()
}

func (cluster *Cluster) SwitchBackupArchiveRemoveOriginal() {
	cluster.Conf.BackupArchiveRemoveOriginal = !cluster.Conf.BackupArchiveRemoveOriginal
}

func (cluster *Cluster) SwitchBackupDiscovery() {
	cluster.Conf.BackupDiscovery = !cluster.Conf.BackupDiscovery
}

func (cluster *Cluster) SwitchBackupVerification() {
	cluster.Conf.BackupVerification = !cluster.Conf.BackupVerification
}

func (cluster *Cluster) SwitchBackupVerificationRegisteredProven() {
	cluster.Conf.BackupVerificationRegisteredProven = !cluster.Conf.BackupVerificationRegisteredProven
}

func (cluster *Cluster) SwitchCloud18OpenDbops() {
	cluster.Conf.Cloud18OpenDbops = !cluster.Conf.Cloud18OpenDbops
}

func (cluster *Cluster) SwitchCloud18SubscribedDbops() {
	cluster.Conf.Cloud18SubscribedDbops = !cluster.Conf.Cloud18SubscribedDbops
}

func (cluster *Cluster) SwitchCloud18OpenSysops() {
	cluster.Conf.Cloud18OpenSysops = !cluster.Conf.Cloud18OpenSysops
}

func (cluster *Cluster) SwitchTopologyStaging() {
	cluster.Conf.TopologyStaging = !cluster.Conf.TopologyStaging
}

func (cluster *Cluster) SwitchMonitorBinlogEvents() {
	cluster.Conf.MonitorBinlogEvents = !cluster.Conf.MonitorBinlogEvents
}
