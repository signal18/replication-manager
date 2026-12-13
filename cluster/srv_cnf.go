// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017 Signal 18 Cloud SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <stephane@signal18.io>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/state"
	"gopkg.in/ini.v1"
)

func (server *ServerMonitor) GetEnv() map[string]string {

	env := map[string]string{
		"%%ENV:NODES_CPU_CORES%%":                                   server.ClusterGroup.Configurator.GetConfigDBCores(),
		"%%ENV:SVC_CONF_ENV_THREAD_POOL_SIZE%%":                     server.ClusterGroup.Configurator.GetConfigThreadPoolSize(server.ClusterGroup.HasSemiSyncObserved()),
		"%%ENV:SVC_CONF_ENV_MAX_CORES%%":                            server.ClusterGroup.Configurator.GetConfigDBCores(),
		"%%ENV:SVC_CONF_ENV_MAX_CONNECTIONS%%":                      server.ClusterGroup.Configurator.GetConfigMaxConnections(),
		"%%ENV:SVC_CONF_ENV_PG_MAX_WAL_SIZE%%":                      server.ClusterGroup.Configurator.GetConfigPGMaxWalSize(),
		"%%ENV:SVC_CONF_ENV_CRC32_ID%%":                             string(server.Id[2:10]),
		configurator.ColumnstoreReplicateIgnoreEnv:                  server.replPluginReplicateIgnore(),
		"%%ENV:SVC_CONF_ENV_SERVER_ID%%":                            string(server.Id[2:10]),
		"%%ENV:SERVER_IP%%":                                         misc.Unbracket(server.GetBindAddress()),
		"%%ENV:SERVER_HOST%%":                                       server.Host,
		"%%ENV:SERVER_PORT%%":                                       server.Port,
		"%%ENV:SVC_CONF_ENV_MYSQL_DATADIR%%":                        server.GetDatabaseDatadir(),
		"%%ENV:SVC_CONF_ENV_MYSQL_TMPDIR%%":                         server.GetConfigVariable("TMPDIR"),
		"%%ENV:SVC_CONF_ENV_MYSQL_SLAVE_LOAD_TMPDIR%%":              server.GetConfigVariable("SLAVE_LOAD_TMPDIR"),
		"%%ENV:SVC_CONF_ENV_MYSQL_LOG_ERROR%%":                      server.GetConfigVariable("LOG_ERROR"),
		"%%ENV:SVC_CONF_ENV_MYSQL_SLOW_QUERY_LOG_FILE%%":            server.GetConfigVariable("SLOW_QUERY_LOG_FILE"),
		"%%ENV:SVC_CONF_ENV_MYSQL_GENERAL_LOG_FILE%%":               server.GetConfigVariable("GENERAL_LOG_FILE"),
		"%%ENV:SVC_CONF_ENV_MYSQL_INNODB_DATA_HOME_DIR%%":           server.GetConfigVariable("INNODB_DATA_HOME_DIR"),
		"%%ENV:SVC_CONF_ENV_MYSQL_INNODB_LOG_GROUP_HOME_DIR%%":      server.GetConfigVariable("INNODB_LOG_GROUP_HOME_DIR"),
		"%%ENV:SVC_CONF_ENV_MYSQL_INNODB_UNDO_DIRECTORY%%":          server.GetConfigVariable("INNODB_UNDO_DIRECTORY"),
		"%%ENV:SVC_CONF_ENV_MYSQL_LOG_BIN%%":                        server.GetConfigVariable("LOG_BIN"),
		"%%ENV:SVC_CONF_ENV_MYSQL_LOG_BIN_INDEX%%":                  server.GetConfigVariable("LOG_BIN_INDEX"),
		"%%ENV:SVC_CONF_ENV_MYSQL_RELAY_LOG%%":                      server.GetConfigVariable("RELAY_LOG"),
		"%%ENV:SVC_CONF_ENV_MYSQL_RELAY_LOG_INDEX%%":                server.GetConfigVariable("RELAY_LOG_INDEX"),
		"%%ENV:SVC_CONF_ENV_MYSQL_ARIA_LOG_DIR_PATH%%":              server.GetConfigVariable("ARIA_LOG_DIR_PATH"),
		"%%ENV:SVC_CONF_ENV_MYSQL_CONFDIR%%":                        server.GetDatabaseConfdir(),
		"%%ENV:SVC_CONF_ENV_CLIENT_BASEDIR%%":                       server.GetDatabaseClientBasedir(),
		"%%ENV:SVC_CONF_ENV_MYSQL_SOCKET%%":                         server.GetDatabaseSocket(),
		"%%ENV:SVC_CONF_ENV_GROUP_REPLICATION_LOCAL_ADDRESS%%":      server.GetGroupReplicationLocalAddress(),
		"%%ENV:SVC_CONF_ENV_WSREP_NODE_ADDRESS%%":                   server.GetWsrepNodeAddress(),
		"%%ENV:SVC_CONF_ENV_MYSQL_ROOT_USER%%":                      server.ClusterGroup.GetDbUser(),
		"%%ENV:SVC_CONF_ENV_MYSQL_ROOT_PASSWORD%%":                  server.ClusterGroup.GetDbPass(),
		"%%ENV:SVC_CONF_ENV_MAX_MEM%%":                              server.ClusterGroup.Configurator.GetConfigInnoDBBPSize(),
		"%%ENV:SVC_CONF_ENV_INNODB_CACHE_SIZE%%":                    server.ClusterGroup.Configurator.GetConfigInnoDBBPSize(),
		"%%ENV:SVC_CONF_ENV_MAX_SESSION_MEM_USED%%":                 strconv.FormatInt(server.ClusterGroup.Configurator.GetConfigMaxSessionMemUsedMB(), 10),
		"%%ENV:SVC_CONF_ENV_TMP_TABLE_SIZE%%":                       server.ClusterGroup.Configurator.GetConfigTmpTableSize(),
		"%%ENV:SVC_CONF_ENV_JOIN_BUFFER_SIZE%%":                     server.ClusterGroup.Configurator.GetConfigJoinBufferSize(),
		"%%ENV:SVC_CONF_ENV_JOIN_BUFFER_SPACE_LIMIT%%":              server.ClusterGroup.Configurator.GetConfigJoinBufferSpaceLimit(),
		"%%ENV:SVC_CONF_ENV_MRR_BUFFER_SIZE%%":                      server.ClusterGroup.Configurator.GetConfigMRRBufferSize(),
		"%%ENV:SVC_CONF_ENV_TOKUDB_CACHE_SIZE%%":                    server.ClusterGroup.Configurator.GetConfigTokuDBBufferSize(),
		"%%ENV:SVC_CONF_ENV_MYISAM_CACHE_SIZE%%":                    server.ClusterGroup.Configurator.GetConfigMyISAMKeyBufferSize(),
		"%%ENV:SVC_CONF_ENV_MYISAM_CACHE_SEGMENTS%%":                server.ClusterGroup.Configurator.GetConfigMyISAMKeyBufferSegements(),
		"%%ENV:SVC_CONF_ENV_ARIA_CACHE_SIZE%%":                      server.ClusterGroup.Configurator.GetConfigAriaCacheSize(),
		"%%ENV:SVC_CONF_ENV_ARIA_CACHE_SEGMENTS%%":                  server.ClusterGroup.Configurator.GetConfigAriaCacheSegments(),
		"%%ENV:SVC_CONF_ENV_QUERY_CACHE_SIZE%%":                     server.ClusterGroup.Configurator.GetConfigQueryCacheSize(),
		"%%ENV:SVC_CONF_ENV_ROCKSDB_CACHE_SIZE%%":                   server.ClusterGroup.Configurator.GetConfigRocksDBCacheSize(),
		"%%ENV:SVC_CONF_ENV_TIDESDB_CACHE_SIZE%%":                   server.ClusterGroup.Configurator.GetConfigTidesDBCacheSize(),
		"%%ENV:SVC_CONF_ENV_TIDESDB_WRITE_BUFFER_SIZE%%":            server.ClusterGroup.Configurator.GetConfigTidesDBWriteBufferSize(),
		"%%ENV:SVC_CONF_ENV_TIDESDB_FLUSH_THREADS%%":                server.ClusterGroup.Configurator.GetConfigTidesDBFlushThreads(),
		"%%ENV:SVC_CONF_ENV_TIDESDB_COMPACTION_THREADS%%":           server.ClusterGroup.Configurator.GetConfigTidesDBCompactionThreads(),
		"%%ENV:SVC_CONF_ENV_S3_CACHE_SIZE%%":                        server.ClusterGroup.Configurator.GetConfigS3CacheSize(),
		"%%ENV:SVC_CONF_ENV_COLUMNSTORE_MEMORY%%":                   server.ClusterGroup.Configurator.GetConfigColumnstoreMemory(),
		"%%ENV:SVC_CONF_ENV_DUCKDB_MEMORY%%":                        server.ClusterGroup.Configurator.GetConfigDuckDBMemory(),
		"%%ENV:SVC_CONF_ENV_COLUMNSTORE_CACHE_SIZE%%":               server.ClusterGroup.Configurator.GetConfigColumnstoreCacheSize(),
		"%%ENV:SVC_CONF_ENV_COLUMNSTORE_UM_MEMORY%%":                server.ClusterGroup.Configurator.GetConfigColumnstoreUMMemory(),
		"%%ENV:SVC_CONF_ENV_DUCKDB_MEMORY_LIMIT%%":                  server.ClusterGroup.Configurator.GetConfigDuckDBMemoryLimit(),
		"%%ENV:SVC_CONF_ENV_DUCKDB_MAX_THREADS%%":                   server.ClusterGroup.Configurator.GetConfigDuckDBMaxThreads(),
		"%%ENV:SVC_CONF_ENV_DUCKDB_DISK%%":                          server.ClusterGroup.Configurator.GetConfigDuckDBDisk(),
		"%%ENV:SVC_CONF_ENV_DUCKDB_MAX_TEMP_DIRECTORY_SIZE%%":       server.ClusterGroup.Configurator.GetConfigDuckDBMaxTempDirectorySize(),
		"%%ENV:IBPINSTANCES%%":                                      server.ClusterGroup.Configurator.GetConfigInnoDBBPInstances(),
		"%%ENV:CHECKPOINTIOPS%%":                                    server.ClusterGroup.Configurator.GetConfigInnoDBIOCapacity(),
		"%%ENV:SVC_CONF_ENV_MAX_IOPS%%":                             server.ClusterGroup.Configurator.GetConfigInnoDBIOCapacityMax(),
		"%%ENV:SVC_CONF_ENV_INNODB_IO_CAPACITY%%":                   server.ClusterGroup.Configurator.GetConfigInnoDBIOCapacity(),
		"%%ENV:SVC_CONF_ENV_INNODB_IO_CAPACITY_MAX%%":               server.ClusterGroup.Configurator.GetConfigInnoDBIOCapacityMax(),
		"%%ENV:SVC_CONF_ENV_INNODB_MAX_DIRTY_PAGE_PCT%%":            server.ClusterGroup.Configurator.GetConfigInnoDBMaxDirtyPagePct(),
		"%%ENV:SVC_CONF_ENV_INNODB_MAX_DIRTY_PAGE_PCT_LWM%%":        server.ClusterGroup.Configurator.GetConfigInnoDBMaxDirtyPagePctLwm(),
		"%%ENV:SVC_CONF_ENV_INNODB_BUFFER_POOL_INSTANCES%%":         server.ClusterGroup.Configurator.GetConfigInnoDBBPInstances(),
		"%%ENV:SVC_CONF_ENV_INNODB_BUFFER_POOL_SIZE%%":              server.ClusterGroup.Configurator.GetConfigInnoDBBPSize(),
		"%%ENV:SVC_CONF_ENV_INNODB_LOG_BUFFER_SIZE%%":               server.ClusterGroup.Configurator.GetConfigInnoDBLogBufferSize(),
		"%%ENV:SVC_CONF_ENV_INNODB_LOG_FILE_SIZE%%":                 server.ClusterGroup.Configurator.GetConfigInnoDBLogFileSize(),
		"%%ENV:SVC_CONF_ENV_INNODB_WRITE_IO_THREADS%%":              server.ClusterGroup.Configurator.GetConfigInnoDBWriteIoThreads(),
		"%%ENV:SVC_CONF_ENV_INNODB_READ_IO_THREADS%%":               server.ClusterGroup.Configurator.GetConfigInnoDBReadIoThreads(),
		"%%ENV:SVC_CONF_ENV_INNODB_PURGE_THREADS%%":                 server.ClusterGroup.Configurator.GetConfigInnoDBPurgeThreads(),
		"%%ENV:SVC_CONF_ENV_INNODB_LRU_FLUSH_SIZE%%":                server.ClusterGroup.Configurator.GetConfigInnoDBLruFlushSize(),
		"%%ENV:SVC_CONF_ENV_PFS_DIGEST_LENGTH%%":                    server.ClusterGroup.Configurator.GetConfigPFSDigestLength(),
		"%%ENV:SVC_CONF_ENV_EXPIRE_LOG_DAYS%%":                      server.ClusterGroup.Configurator.GetConfigExpireLogDays(),
		"%%ENV:SVC_CONF_ENV_RELAY_SPACE_LIMIT%%":                    server.ClusterGroup.Configurator.GetConfigRelaySpaceLimit(),
		"%%ENV:SVC_CONF_ENV_MAX_BINLOG_TOTAL_SIZE%%":                server.ClusterGroup.Configurator.GetConfigMaxBinlogTotalSize(),
		"%%ENV:SVC_CONF_ENV_GCOMM%%":                                server.ClusterGroup.GetGComm(server),
		"%%ENV:SVC_CONF_ENV_GROUP_REPLICATION_WHITELIST%%":          server.ClusterGroup.GetGroupReplicationWhiteList(),
		"%%ENV:SVC_NAMESPACE%%":                                     server.ClusterGroup.Name,
		"%%ENV:SVC_NAME%%":                                          server.Name,
		"%%ENV:SVC_CONF_ENV_SST_METHOD%%":                           server.ClusterGroup.Conf.MultiMasterWsrepSSTMethod,
		"%%ENV:SVC_CONF_ENV_DOMAIN_ID%%":                            server.ClusterGroup.Configurator.GetConfigReplicationDomain(server.ClusterGroup.Name),
		"%%ENV:SVC_CONF_ENV_SLAVE_PARALLEL_THREADS%%":               strconv.Itoa(server.ClusterGroup.Configurator.GetConfigDBReplicationParallelThreads()),
		"%%ENV:SVC_CONF_ENV_SLAVE_DOMAIN_PARALLEL_THREADS%%":        strconv.Itoa(server.ClusterGroup.Configurator.GetConfigDBReplicationDomainParallelThreads()),
		"%%ENV:SVC_CONF_ENV_SST_RECEIVER_PORT%%":                    server.SSTPort,
		"%%ENV:SVC_CONF_ENV_REPLICATION_MANAGER_ADDR%%":             server.ClusterGroup.Conf.MonitorAddress + ":" + server.ClusterGroup.Conf.HttpPort,
		"%%ENV:SVC_CONF_ENV_REPLICATION_MANAGER_URL%%":              server.ClusterGroup.Conf.MonitorAddress + ":" + server.ClusterGroup.Conf.APIPort,
		"%%ENV:SVC_CONF_ENV_REPLICATION_MANAGER_URL_HOST%%":         server.ClusterGroup.Conf.MonitorAddress,
		"%%ENV:SVC_CONF_ENV_REPLICATION_MANAGER_URL_PORT%%":         server.ClusterGroup.Conf.APIPort,
		"%%ENV:ENV:SVC_CONF_ENV_REPLICATION_MANAGER_HOST_NAME%%":    server.Host,
		"%%ENV:ENV:SVC_CONF_ENV_REPLICATION_MANAGER_HOST_PORT%%":    server.Port,
		"%%ENV:ENV:SVC_CONF_ENV_REPLICATION_MANAGER_CLUSTER_NAME%%": server.ClusterGroup.Name,
		"%%ENV:SVC_CONF_ENV_BINARY_LOG_NAME%%":                      server.GetBinaryLogName(),
		"%%ENV:SVC_CONF_ENV_ERROR_LOG%%":                            server.GetDbErrorLog(),
		"%%ENV:SVC_CONF_ENV_SLOW_LOG%%":                             server.GetDbSlowLog(),
		"%%ENV:SVC_CONF_ENV_JOBS_DATADIR%%":                         server.GetJobDatadir(),
		"%%ENV:SVC_CONF_ENV_AUDIT_LOG%%":                            server.GetServerAuditFilePath(),
		"%%ENV:SVC_CONF_ENV_SQL_ERROR_LOG%%":                        server.GetSqlErrorLogFilename(),
		"%%ENV:SVC_CONF_ENV_LOG_ROTATE_MAX_AGE%%":                   fmt.Sprintf("%d", server.ClusterGroup.Conf.LogRotateMaxAge),
		"%%ENV:SVC_CONF_ENV_JOBS_MODE%%":                            server.ClusterGroup.Conf.SchedulerJobsMode,
		"%%ENV:SVC_CONF_ENV_JOBS_CLI_FETCH%%":                       strconv.FormatBool(server.ClusterGroup.Conf.SchedulerJobsCliFetch),
		"%%ENV:SVC_CONF_ENV_JOBS_CLI_SHA256%%":                      server.ClusterGroup.jobsCliServedSHA256(),
		"%%ENV:GENLINE%%":                                           fmt.Sprintf("Generated by Signal18 replication-manager %s on %s \n", server.ClusterGroup.RepMgrVersion, time.Now().Format(time.RFC3339)),
	}
	// the S3 engine backend (prov-db-s3-provider): engine_s3.cnf on the node holds its keys,
	// the only place MariaDB reads them; never logged, never in a JSON
	for k, v := range server.ClusterGroup.S3EngineBackend().env(server.configVersion()) {
		env[k] = v
	}
	// the release the files are rendered for: the optimizer_switch flags it refuses are left out
	// (configurator.FilterOptimizerSwitch)
	env[configurator.DBVersionEnv] = configurator.DBVersionEnvValue(server.configVersion())
	return env
}

// GetDatabaseDatadir returns the database data directory from variables
// If the data is not exists, it will return the default datadir
// If the server is localhost, default will return server.Datadir + "/var"
// If the server is slapOS, default will return server.SlapOSDatadir + "/var/lib/mysql"
// If the server is not localhost or slapOS, default will return "/var/lib/mysql"
func (server *ServerMonitor) GetDatabaseDatadir() string {

	// If sensitive variables is not loaded, reload it
	if server.SensitiveVariables == nil {
		server.ReloadSaveInfosVariables()
	}

	// Check if DATADIR is exists
	if value, ok := server.SensitiveVariables.CheckAndGet("DATADIR"); ok && value != "" {
		value, _ := strings.CutSuffix(value, "/")
		return value
	}

	// If server is localhost or slapOS return the default datadir based on the server
	if server.ClusterGroup.Conf.ProvOrchestrator == config.ConstOrchestratorLocalhost {
		return server.Datadir + "/var"
	} else if server.ClusterGroup.Conf.ProvOrchestrator == config.ConstOrchestratorSlapOS {
		return server.SlapOSDatadir + "/var/lib/mysql"
	}

	// Return the default datadir
	return "/var/lib/mysql"
}

func (server *ServerMonitor) GetDatabaseConfdir() string {
	if server.ClusterGroup.Conf.ProvOrchestrator == config.ConstOrchestratorLocalhost {
		return server.Datadir + "/init/etc/mysql"
	} else if server.ClusterGroup.Conf.ProvOrchestrator == config.ConstOrchestratorSlapOS {
		return server.SlapOSDatadir + "/etc/mysql"
	}
	return "/etc/mysql"
}

func (server *ServerMonitor) GetDatabaseBinary() string {
	if server.ClusterGroup.Conf.ProvOrchestrator == config.ConstOrchestratorLocalhost {
		return server.ClusterGroup.Conf.ProvDBBinaryBasedir + "/mysqld"
	} else if server.ClusterGroup.Conf.ProvOrchestrator == config.ConstOrchestratorSlapOS {
		return server.SlapOSDatadir + "/usr/sbin/mysqld"
	}
	return "/usr/sbin/mysqld"
}
func (server *ServerMonitor) GetDatabaseSocket() string {
	if server.ClusterGroup.Conf.ProvOrchestrator == config.ConstOrchestratorLocalhost {
		return server.Datadir + "/" + server.Id + ".sock"
	} else if server.ClusterGroup.Conf.ProvOrchestrator == config.ConstOrchestratorSlapOS {
		return server.SlapOSDatadir + "/var/mysqld.sock"
	}
	return "/var/run/mysqld/mysqld.sock"
}

func (server *ServerMonitor) GetDatabaseClientBasedir() string {
	if server.ClusterGroup.Conf.ProvOrchestrator == config.ConstOrchestratorLocalhost {
		return server.ClusterGroup.Conf.ProvDBClientBasedir
	} else if server.ClusterGroup.Conf.ProvOrchestrator == config.ConstOrchestratorSlapOS {
		return server.SlapOSDatadir + "/usr/bin/"
	}
	return "/usr/bin"
}

func (server *ServerMonitor) GetDbErrorLog() string {

	if v, ok := server.SensitiveVariables.CheckAndGet("LOG_ERROR"); ok && v != "" {
		if strings.HasPrefix(v, "/") {
			return v
		} else {
			return server.GetDatabaseDatadir() + "/" + v
		}
	}

	// If has nosplitpath
	if server.ClusterGroup.Configurator.HaveTag(configurator.TypeDB, "nosplitpath") {
		return server.GetDatabaseDatadir() + "/error.log"
	}

	return server.GetDatabaseDatadir() + "/.system/logs/error.log"
}

func (server *ServerMonitor) GetDbSlowLog() string {

	if v, ok := server.SensitiveVariables.CheckAndGet("SLOW_QUERY_LOG_FILE"); ok && v != "" {
		if strings.HasPrefix(v, "/") {
			return v
		} else {
			return server.GetDatabaseDatadir() + "/" + v
		}
	}

	// If has nosplitpath
	if server.ClusterGroup.Configurator.HaveTag(configurator.TypeDB, "nosplitpath") {
		return server.GetDatabaseDatadir() + "/slow-query.log"
	}

	return server.GetDatabaseDatadir() + "/.system/logs/slow-query.log"
}

func (server *ServerMonitor) GetServerAuditFilePath() string {

	if v, ok := server.SensitiveVariables.CheckAndGet("SERVER_AUDIT_FILE_PATH"); ok && v != "" {
		if strings.HasPrefix(v, "/") {
			return v
		} else {
			return server.GetDatabaseDatadir() + "/" + v
		}
	}

	// If has nosplitpath
	if server.ClusterGroup.Configurator.HaveTag(configurator.TypeDB, "nosplitpath") {
		return server.GetDatabaseDatadir() + "/server_audit.log"
	}

	return server.GetDatabaseDatadir() + "/.system/logs/server_audit.log"
}

func (server *ServerMonitor) GetSqlErrorLogFilename() string {
	if v, ok := server.SensitiveVariables.CheckAndGet("SQL_ERROR_LOG_FILENAME"); ok && v != "" {
		if strings.HasPrefix(v, "/") {
			return v
		} else {
			return server.GetDatabaseDatadir() + "/" + v
		}
	}

	// If has nosplitpath
	if server.ClusterGroup.Configurator.HaveTag(configurator.TypeDB, "nosplitpath") {
		return server.GetDatabaseDatadir() + "/sql_errors.log"
	}

	return server.GetDatabaseDatadir() + "/.system/logs/sql_errors.log"
}

func (server *ServerMonitor) GetConfigVariable(variable string) string {
	// if server.Variables == nil {
	// 	return ""
	// }
	// value := server.Variables[variable]
	// return value
	return server.Variables.Get(variable)
}

func (server *ServerMonitor) GetDatabaseConfig() error {
	server.configGenMutex.Lock()
	defer server.configGenMutex.Unlock()
	return server.getDatabaseConfig(true)
}

func (server *ServerMonitor) GetDummyConfig() error {
	server.configGenMutex.Lock()
	defer server.configGenMutex.Unlock()
	return server.getDatabaseConfig(false)
}

// ProcessDummyConfigSendCookie checks if this server has a dummy config send cookie,
// and if so, processes it by generating and sending the config file
func (server *ServerMonitor) ProcessDummyConfigSendCookie() error {
	cluster := server.ClusterGroup

	if server.IsIgnored() {
		return nil
	}

	if !server.HasWaitDummyConfigSendCookie() {
		return nil
	}

	if cluster == nil || cluster.Conf == nil {
		server.DelWaitDummyConfigSendCookie()
		return fmt.Errorf("dummy config send requires initialized cluster")
	}

	// Lock to prevent concurrent config generation AND protect the config.tar.gz file
	// during the send operation. The lock will be held until the entire operation completes
	// (including the wait and send) to prevent another goroutine from regenerating the
	// config.tar.gz while it's being transmitted.
	server.configGenMutex.Lock()
	defer server.configGenMutex.Unlock()

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg,
		"Found dummy config send cookie for server %s", server.URL)

	// Re-check cookie after acquiring lock (another goroutine might have processed it)
	if !server.HasWaitDummyConfigSendCookie() {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg,
			"Cookie already processed by another goroutine for server %s", server.URL)
		return nil
	}

	// Get the cookie modification time before deletion
	cookieModTime, modTimeErr := server.GetWaitDummyConfigSendCookieModTime()
	if modTimeErr != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr,
			"Failed to get cookie modtime for server %s: %s", server.URL, modTimeErr)
		// Still try to proceed even if we can't get modtime
		cookieModTime = time.Now().Add(-5 * time.Second) // Assume it's been at least 5 seconds
	}

	// Remove the cookie first to prevent re-processing
	server.DelWaitDummyConfigSendCookie()

	// Generate dummy config without double locking
	err := server.getDatabaseConfig(false)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr,
			"Failed to generate dummy config for server %s: %s", server.URL, err)
		return err
	}

	// Send the config file - still protected by the lock held above via defer
	// This ensures no other goroutine can regenerate config.tar.gz during transmission
	configFile := filepath.Join(server.Datadir, "config.tar.gz")
	return server.sendDummyConfigWithWait(configFile, cookieModTime)
}

// sendDummyConfigWithWait sends the dummy config file after ensuring client listener is ready
func (server *ServerMonitor) sendDummyConfigWithWait(configFile string, cookieModTime time.Time) error {
	cluster := server.ClusterGroup

	// Calculate time elapsed since cookie creation
	elapsed := time.Since(cookieModTime)
	minWaitTime := 2 * time.Second // Minimum wait to ensure client listener is ready

	// If not enough time has passed, wait for the remaining duration
	if elapsed < minWaitTime {
		waitDuration := minWaitTime - elapsed
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg,
			"Waiting %v before sending dummy config to ensure client listener is ready for server %s",
			waitDuration, server.URL)
		time.Sleep(waitDuration)
	}

	// Send the config file using SSTRunSender
	// Uses the server's pre-defined Host and SSTPort
	// progress=nil: this is a config-sync transfer, not a reseed -- see
	// SSTProgressSink's doc comment for why it must not write reseed progress
	// counters (could corrupt an unrelated reseed in progress on this same
	// server).
	err := cluster.SSTRunSender(configFile, server, false, nil)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr,
			"Failed to send dummy config for server %s: %s", server.URL, err)
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
			"Successfully sent dummy config for server %s", server.URL)
	}

	return err
}

func (server *ServerMonitor) getDatabaseConfig(preserve bool) error {
	cluster := server.ClusterGroup

	if server.IsIgnored() {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Skipping config generation for ignored server %s", server.URL)
		return nil
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Database Config generation "+server.Datadir+"/config.tar.gz")
	if server.IsCompute {
		cluster.Configurator.AddTag(configurator.TypeDB, "spider")
	}

	err := cluster.Configurator.GenerateDatabaseConfig(server.Datadir, cluster.Conf.WorkingDir+"/"+cluster.Name, server.GetDatabaseBasedir(), server.GetEnv(), cluster.RepMgrVersion, preserve, server.unknownConfigVariables())
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Database Config generation "+server.Datadir+"/config.tar.gz error: %s", err)
		return err
	}

	server.IsConfigGen = true
	return nil
}

func (server *ServerMonitor) PreserveConfigPath() {
	srcpath := filepath.Join(server.Datadir, "init/etc/mysql/replication-manager.d/default_path.cnf")
	destpath := filepath.Join(server.Datadir, "default_path.cnf")

	// Check if the source file exists before copying
	if _, err := os.Stat(srcpath); err == nil {
		misc.CopyFile(srcpath, destpath)
	}
}

func (server *ServerMonitor) RemovePreservedConfigPath() {
	filename := filepath.Join(server.Datadir, "default_path.cnf")

	// Check if the source file exists before copying
	if _, err := os.Stat(filename); err == nil {
		os.Remove(filename)
	}
}

func (server *ServerMonitor) ReadVariablesFromConfigs() {
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		// Error is already logged inside ReadVariablesFromConfigFile
		server.ReadVariablesFromConfigFile(filepath.Join(server.Datadir, "dummy.cnf"), "config", true)
	}()

	go func() {
		defer wg.Done()
		// Error is already logged inside ReadVariablesFromConfigFile
		server.ReadVariablesFromConfigFile(filepath.Join(server.Datadir, "current.cnf"), "deployed", true)
	}()

	wg.Wait()

	server.ReadPreservedVariables()
	// Always rewrite delta to ensure consistency with preserved state.
	// This also cleans up stale delta files from upgrades where
	// WriteDeltaVariables wasn't called after preserve actions.
	server.WriteDeltaVariables()
	server.IsNeedPathCheck = true
}

func (server *ServerMonitor) GetDatabaseDynamicConfig(filter string, cmd string) string {
	cluster := server.ClusterGroup
	mydynamicconf, err := cluster.Configurator.GetDatabaseDynamicConfig(filter, cmd, server.Datadir)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "%s", err)
	}
	return mydynamicconf
}

func (server *ServerMonitor) GetSlaveVariables() SlaveVariables {
	svar := SlaveVariables{}
	// if server.Variables == nil {
	// 	return svar
	// }

	if v, ok := server.Variables.CheckAndGet("SLAVE_PARALLEL_MODE"); ok {
		svar.SlaveParallelMode = v
	}

	if v, ok := server.Variables.CheckAndGet("SLAVE_TYPE_CONVERSIONS"); ok {
		svar.SlaveTypeConversions = v
	}

	if v, ok := server.Variables.CheckAndGet("SLAVE_PARALLEL_MAX_QUEUED"); ok {
		mq, err := strconv.Atoi(v)
		if err == nil {
			svar.SlaveParallelMaxQueued = mq
		}
	}

	if v, ok := server.Variables.CheckAndGet("SLAVE_PARALLEL_THREADS"); ok {
		pt, err := strconv.Atoi(v)
		if err == nil {
			svar.SlaveParallelThreads = pt
		}
	}

	if v, ok := server.Variables.CheckAndGet("SLAVE_PARALLEL_WORKERS"); ok {
		pw, err := strconv.Atoi(v)
		if err == nil {
			svar.SlaveParallelWorkers = pw
		}
	}

	return svar
}

func (server *ServerMonitor) GetBinaryLogName() string {
	cluster := server.ClusterGroup

	// If no variables loaded, load them from disk
	if server.SensitiveVariables == nil {
		server.ReloadSaveInfosVariables()
	}

	binlogname := server.SensitiveVariables.Get("LOG_BIN_BASENAME")
	if binlogname != "" {
		parts := strings.Split(binlogname, "/")
		return parts[len(parts)-1]
	}

	return cluster.Conf.ProvDBBinaryLogName
}

func (server *ServerMonitor) GetBinaryLogDir() string {
	// If no variables loaded, load them from disk
	if server.SensitiveVariables == nil {
		server.ReloadSaveInfosVariables()
	}

	binlogname := server.SensitiveVariables.Get("LOG_BIN_BASENAME")
	if binlogname != "" {
		parts := strings.Split(binlogname, "/")
		return strings.Join(parts[:len(parts)-1], "/")
	}

	if server.ClusterGroup.Configurator.HaveTag(configurator.TypeDB, "nosplitpath") {
		return server.GetDatabaseDatadir()
	}

	return server.GetDatabaseDatadir() + "/.system/repl"
}

// GetJobDatadir is where the database jobs keep their logs, checkpoints and locks on the
// database host: <datadir>/.system/jobs, or out of the datadir with the nosplitpath tag and on a
// server that does not ignore .system, which would list it as a database and fail every
// --all-databases dump on it (#2202).
func (server *ServerMonitor) GetJobDatadir() string {
	if server.ClusterGroup.Configurator.HaveTag(configurator.TypeDB, "nosplitpath") || !server.IsSystemDirIgnored() {
		return "/var/lib/replication-manager-jobs"
	}

	return server.GetDatabaseDatadir() + "/.system/jobs"
}

// IsSystemDirIgnored tells whether the server hides the .system folder of its datadir from its
// databases. MariaDB lists every folder ignore_db_dirs does not name (the configurator's
// default_path.cnf names .system), as #mysql50#.system; MySQL and Percona list no hidden folder
// (5.7 skips it, 8.0 lists no folder at all). Unknown, before the version and variables are read,
// it keeps the configurator's layout. The value is read as the server reports it
// (SensitiveVariables): the values of Variables are upper-cased, and folder names are not.
func (server *ServerMonitor) IsSystemDirIgnored() bool {
	if server.DBVersion == nil || server.SensitiveVariables == nil || !server.DBVersion.IsMariaDB() {
		return true
	}
	dirs, ok := server.SensitiveVariables.CheckAndGet("IGNORE_DB_DIRS")
	if !ok {
		return true
	}
	for _, dir := range strings.Split(dirs, ",") {
		if strings.TrimSpace(dir) == ".system" {
			return true
		}
	}
	return false
}

func (server *ServerMonitor) CreateLocalCnf(cnf string) error {
	// Create the directory if it doesn't exist
	parent := filepath.Dir(cnf)
	if _, err := os.Stat(parent); os.IsNotExist(err) {
		if err = os.MkdirAll(parent, 0755); err != nil {
			return err
		}
	}

	// Create the dummy.cnf file
	return os.WriteFile(cnf, []byte("[mysqld]\n!includedir "+filepath.Join(server.Datadir, "init/etc/mysql/conf.d")+"\n"), 0644)
}

func (server *ServerMonitor) LoadFromTempConfigFile(srcpath, dstpath string) error {
	vars := make([]string, 0)

	_, err := os.Stat(srcpath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	srcfile, err := os.Open(srcpath)
	if err != nil {
		return err
	}
	defer srcfile.Close()

	// Read the file content
	scanner := bufio.NewScanner(srcfile)
	for scanner.Scan() {
		line := scanner.Text()

		// Pass through unknown variable markers from dbjobs validation
		if strings.HasPrefix(line, "# unknown:") {
			vars = append(vars, line)
			continue
		}

		// Only process lines that start with --
		if !strings.HasPrefix(line, "--") {
			continue
		}

		// Remove the -- prefix and trim whitespace
		line = strings.TrimSpace(strings.TrimPrefix(line, "--"))
		line = strings.NewReplacer("\u2018", "'", "\u2019", "'").Replace(line)
		if line == "" {
			continue
		}

		vars = append(vars, line)
	}

	dstFile, err := os.OpenFile(dstpath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	defer dstFile.Close()

	_, err = dstFile.WriteString("[mysqld]\n")
	if err != nil {
		return err
	}

	for _, v := range vars {
		_, err = dstFile.WriteString(v + "\n")
		if err != nil {
			return err
		}
	}

	return nil
}

func (server *ServerMonitor) ReadVariablesFromConfigFile(srcpath string, cnftype string, empty bool) error {
	cluster := server.ClusterGroup
	var err error

	var lastUpdate *time.Time
	switch cnftype {
	case "deployed":
		lastUpdate = &server.LastConfigUpdate.Deployed
	case "config":
		lastUpdate = &server.LastConfigUpdate.Config
	default:
		return fmt.Errorf("invalid config type: %s", cnftype)
	}

	finfo, err := os.Stat(srcpath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}

		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error checking file %s: %s", srcpath, err)
		return err
	}

	if !lastUpdate.IsZero() && !lastUpdate.Before(finfo.ModTime()) {
		// No need to read the file if it hasn't changed
		return nil
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Reading %s variables from %s", cnftype, srcpath)

	*lastUpdate = finfo.ModTime()

	if server.VariablesMap == nil {
		server.VariablesMap = config.NewVariablesMap()
	}

	// Clear all previous values
	if empty {
		switch cnftype {
		case "deployed":
			server.VariablesMap.EmptyDeployedValues()
		case "config":
			server.VariablesMap.EmptyConfigValues()
		}
	}

	// Read the file
	section, err := config.LoadMySQLConfigSection(srcpath)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error reading file %s: %s", srcpath, err)
		return err
	}

	redactedSection := formatIniSectionRedacted(section)
	if redactedSection != "" {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlDbg,
			"Redacted mysqld section (%s) from %s:\n%s", cnftype, srcpath, redactedSection)
	}

	err = server.VariablesMap.LoadFromSection(section, cnftype)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error reading file %s: %s", srcpath, err)
		return err
	}

	// Parse unknown variable markers from dbjobs validation (# unknown:varname=value)
	// These markers are preserved in the cnf file by LoadFromTempConfigFile.
	// They must NOT be in delta or preserved (both deployed to DB = crash on restart).
	// Route them to agreed.cnf with an explicit message so the user can see and fix.
	if cnftype == "config" {
		// Read comments from the file — ini parser skips them, so we scan directly.
		// This is the same file already loaded above, but comments need raw access.
		if data, readErr := os.ReadFile(srcpath); readErr == nil {
			for _, line := range strings.Split(string(data), "\n") {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, "# unknown:") {
					varExpr := strings.TrimPrefix(line, "# unknown:")
					parts := strings.SplitN(varExpr, "=", 2)
					varName := strings.TrimSpace(parts[0])
					varValue := ""
					if len(parts) > 1 {
						varValue = strings.TrimSpace(parts[1])
					}
					if varName != "" {
						// Normalize to match map keys
						normalizedName := strings.ToLower(strings.TrimSpace(
							strings.TrimPrefix(strings.ReplaceAll(varName, "-", "_"), "loose_")))

						// the running server reports it: it is known, whatever the check said (a
						// check run without the server's plugins marked every engine variable)
						if vs, exists := server.VariablesMap.CheckAndGet(normalizedName); exists && vs.Runtime != nil {
							continue
						}

						// Remove from preserved if present (would crash DB)
						if vs, exists := server.VariablesMap.CheckAndGet(normalizedName); exists {
							if vs.IsPreserved() {
								vs.Preserved = nil
								cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
									"Removed unknown variable %s from preserved (would crash DB on restart)", varName)
							}
						}

						// Set Config and Preserved equal so delta skips it and it routes to agreed
						server.VariablesMap.SetConfigValue(normalizedName, varValue)
						if vs, exists := server.VariablesMap.CheckAndGet(normalizedName); exists {
							vs.Preserved = vs.Config
							vs.PreservedSource = "unknown-variable"
						}
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
							"Unknown variable detected by DB on %s: %s — removed from delta/preserved, added to agreed for review", server.URL, varName)
					}
				}
			}
		}
	}

	return nil
}

func formatIniSectionRedacted(section *ini.Section) string {
	if section == nil {
		return ""
	}

	var builder strings.Builder
	builder.WriteString("[")
	builder.WriteString(section.Name())
	builder.WriteString("]\n")

	for _, key := range section.Keys() {
		// Use shadow values to reflect last-wins behavior in logs.
		shadowValues := key.ValueWithShadows()
		selectedValue := key.Value()
		if len(shadowValues) > 0 {
			selectedValue = shadowValues[len(shadowValues)-1]
		}
		redactedValue := redactIniValue(key.Name(), selectedValue)
		redactedShadows := make([]string, len(shadowValues))
		for i, value := range shadowValues {
			redactedShadows[i] = redactIniValue(key.Name(), value)
		}

		builder.WriteString(key.Name())
		builder.WriteString(" = ")
		builder.WriteString(redactedValue)
		builder.WriteString(" (shadows: ")
		if len(redactedShadows) == 0 {
			builder.WriteString("none")
		} else {
			builder.WriteString(strings.Join(redactedShadows, ", "))
		}
		builder.WriteString(")\n")
	}

	return strings.TrimRight(builder.String(), "\n")
}

func redactIniValue(keyName string, value string) string {
	if config.IsSecretVariableName(keyName) {
		return config.RedactedValue
	}
	return value
}

// clusterLevelPreservedNames are the variables a 01_preserved.cnf writes for the cluster file (the
// line after "# preserved:cluster-level"), lower case, "-" read as "_".
func clusterLevelPreservedNames(path string) map[string]bool {
	return preservedFileNames(path, true)
}

// preservedFileNames are the variables a 01_preserved.cnf writes (clusterOnly: only those after
// "# preserved:cluster-level"), lower case, "-" read as "_", with and without loose_.
func preservedFileNames(path string, clusterOnly bool) map[string]bool {
	out := map[string]bool{}
	b, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	next := false
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "# preserved:cluster-level" {
			next = true
			continue
		}
		if next || (!clusterOnly && !strings.HasPrefix(line, "#") && !strings.HasPrefix(line, "[")) {
			if name, _, ok := strings.Cut(line, "="); ok {
				name = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(name), "-", "_"))
				out[strings.TrimPrefix(name, "loose_")] = true
				out[name] = true
			}
			next = false
		}
	}
	return out
}

func (server *ServerMonitor) ReadPreservedVariables() error {
	cluster := server.ClusterGroup

	if server.VariablesMap == nil {
		server.VariablesMap = config.NewVariablesMap()
	}

	// the cluster file's values of a previous merge released first (a value the cluster file no
	// longer holds is no longer preserved; the merge below sets the others again): kept, the next
	// pass would take them for server-specific ones
	server.VariablesMap.Range(func(k, v any) bool {
		if varState, ok := v.(*config.VariableState); ok && varState.PreservedSource == "cluster-level" {
			varState.Preserved, varState.PreservedSource, varState.PreservedPriority = nil, "", 0
		}
		return true
	})
	// PRIORITY 1: Load server-specific 01_preserved.cnf (highest priority)
	server.VariablesMap.LoadFromConfigFile(filepath.Join(server.Datadir, "01_preserved.cnf"), "preserved")

	// Mark all loaded variables as server-specific (Priority 1), but those the file carries for the
	// cluster file ("# preserved:cluster-level" before them, WritePreservedVariables): they stay the
	// cluster's, released below when the cluster file no longer holds them
	fromCluster := clusterLevelPreservedNames(filepath.Join(server.Datadir, "01_preserved.cnf"))
	// only the variables the file writes: a value held in memory from 03_agreed.cnf or an
	// unknown-variable marker is no server-specific preserve (marked one, an agreed 128M kept the
	// cluster's s3_pagecache_buffer_size out of 01_preserved.cnf, a test child 07/12)
	inFile := preservedFileNames(filepath.Join(server.Datadir, "01_preserved.cnf"), false)
	server.VariablesMap.Range(func(k, v any) bool {
		if varState, ok := v.(*config.VariableState); ok {
			name, _ := k.(string)
			if varState.Preserved != nil && (inFile[strings.ToLower(name)] || inFile[strings.ToLower(varState.VariableName)]) {
				varState.PreservedSource = "server-specific"
				varState.PreservedPriority = 1
				if fromCluster[strings.ToLower(varState.VariableName)] {
					varState.PreservedSource, varState.PreservedPriority = "cluster-level", 2
				}
				varState.IsExcludedFromCluster = false
			}
		}
		return true
	})

	// the file's cluster-level values released too: the merge below sets those the cluster file
	// still holds
	server.VariablesMap.Range(func(k, v any) bool {
		if varState, ok := v.(*config.VariableState); ok && varState.PreservedSource == "cluster-level" {
			varState.Preserved, varState.PreservedSource, varState.PreservedPriority = nil, "", 0
		}
		return true
	})

	// PRIORITY 2: the cluster-level preserved variables (overridden by server-specific ones only)
	server.mergeClusterPreserved()

	// LEGACY SUPPORT: Still honor ProvDBConfigPreserveVars for backward compatibility
	// This will be deprecated in future versions
	if cluster.Conf.ProvDBConfigPreserveVars != "" {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
			"ProvDBConfigPreserveVars is deprecated. Please migrate to cluster-level preserved_variables.cnf")

		list := strings.Split(cluster.Conf.ProvDBConfigPreserveVars, ";")
		for _, opt := range list {
			opt = strings.TrimSpace(opt)
			if opt == "" {
				continue
			}

			value := ""
			parts := strings.SplitN(opt, "=", 2)
			if len(parts) == 2 {
				opt = parts[0]
				value = parts[1]
			}

			isMap := strings.Contains(value, "=")

			key := strings.ToUpper(opt)
			if v, ok := server.VariablesMap.CheckAndGet(key); ok {
				v.SetPreservedValue(value)
			} else if value != "" {
				v = new(config.VariableState)
				if isMap {
					v.Preserved = make(config.MapValue)
				} else {
					v.Preserved = new(config.SingleValue)
				}
				v.SetPreservedValue(value)

				server.VariablesMap.Store(key, v)
			}
		}
	}

	// Load accepted variables from agreed.cnf so they survive repman restarts
	// and stay out of delta until the DB is restarted with the compliance value.
	// Only set Preserved on variables not already preserved at higher priority
	// (server-specific or cluster-level) to avoid overwriting explicit preserve decisions.
	agreedPath := filepath.Join(server.Datadir, "03_agreed.cnf")
	if section, err := config.LoadMySQLConfigSection(agreedPath); err == nil && section != nil {
		for _, key := range section.Keys() {
			varname := config.NormalizeConfigVarName(key.Name())
			if vs, exists := server.VariablesMap.CheckAndGet(varname); exists {
				if vs.Preserved != nil {
					continue // already preserved at higher priority
				}
			}
			server.VariablesMap.SetPreservedValue(varname, key.Value())
		}
	}

	// Load dropped variables state from disk
	droppedpath := filepath.Join(server.Datadir, "dropped_variables.json")
	if data, err := os.ReadFile(droppedpath); err == nil {
		var droppedVars []string
		if err := json.Unmarshal(data, &droppedVars); err == nil {
			for _, varName := range droppedVars {
				if varState, exists := server.VariablesMap.ToNewMap()[varName]; exists {
					varState.Dropped = true
				}
			}
		}
	}

	return nil
}

// mergeClusterPreserved sets the cluster-level preserved variables (preserved_variables.cnf) on the
// server, PRIORITY 2: it replaces the server's own preserved_variables.cnf mechanism of old
// (ProvDBConfigPreserveVars). A cluster value wins over anything the server holds for the variable
// (its config, deployed or runtime value, a value agreed or accepted in 03_agreed.cnf, released by
// the dynamic resize) but a server-specific preserved value (01_preserved.cnf, its explicit
// preserve) and a server excluded from it. A variable the database does not know (its config check
// marked it unknown: a preserved line would stop it at its restart) is not applied: WARN0381 names
// the variable, the server and what holds it. Run at every read of the preserved variables and
// before each write of the files, so no other path (an agreed value, an unknown marker, a release)
// leaves a cluster value out of 01_preserved.cnf (seen twice on a test child, 05/12 and 07/12).
func (server *ServerMonitor) mergeClusterPreserved() {
	cluster := server.ClusterGroup
	if cluster == nil || server.VariablesMap == nil {
		return
	}
	cluster.preservedVarsMutex.RLock()
	defer cluster.preservedVarsMutex.RUnlock()
	for varName, value := range cluster.preservedVars {
		name := config.NormalizeConfigVarName(strings.ToLower(varName)) // LOOSE_X and X are one variable
		if excludeMap, hasExclusions := cluster.preservedVarsExcludeServers[varName]; hasExclusions && excludeMap[server.Id] {
			if v, exists := server.VariablesMap.CheckAndGet(name); exists {
				v.IsExcludedFromCluster = true
			}
			continue
		}
		v, exists := server.VariablesMap.CheckAndGet(name)
		if exists && v.Preserved != nil && v.PreservedSource == "server-specific" {
			continue // the server's own explicit preserve wins
		}
		if exists && v.PreservedSource == "unknown-variable" && v.Runtime == nil {
			// the config check marked it unknown and the running server does not report it: the
			// value is written all the same, with loose_ (WritePreservedVariables: no runtime
			// value), so a server that does not know it starts and ignores it; WARN0381 says the
			// value may not apply. A server that reports it (the check ran without its plugin:
			// s3_pagecache_buffer_size, a test child 07/12) takes it like any other.
			cluster.ConfigStateMachine.AddState("WARN0381", state.State{ErrType: config.LvlWarn, ErrKey: "WARN0381", ServerUrl: server.URL, ErrFrom: "CONF",
				ErrDesc: fmt.Sprintf(clusterError["WARN0381"], varName, value, server.URL, "the database does not report the variable and its config check marked it unknown: written with loose_, it applies only if the server knows it")})
		}
		if !exists {
			v = config.NewVariableState(name)
			server.VariablesMap.Set(name, v)
		}
		// empty: preserve whatever is deployed
		v.Preserved = nil
		v.SetPreservedValue(value)
		v.PreservedSource = "cluster-level"
		v.PreservedPriority = 2
		v.IsExcludedFromCluster = false
	}
}

func (server *ServerMonitor) WriteDeltaVariables() error {
	cluster := server.ClusterGroup
	deltapath := filepath.Join(server.Datadir, "02_delta.cnf")

	if server.IsIgnored() {
		return nil
	}

	// Skip delta computation when the server is down. Without both config snapshots
	// (dummy.cnf from tags + current.cnf from deployed), the diff is unreliable:
	// missing dummy.cnf makes every deployed variable look deprecated, and missing
	// current.cnf makes every expected variable look like drift.
	if server.IsDown() {
		return nil
	}

	// Also skip if we don't have both config and deployed data loaded.
	// This catches edge cases where files are missing regardless of server state.
	if server.VariablesMap == nil || !server.VariablesMap.HasConfigValues() || !server.VariablesMap.HasDeployedValues() {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg,
			"Skipping delta computation for %s: incomplete config data (config=%v, deployed=%v)",
			server.URL, server.VariablesMap != nil && server.VariablesMap.HasConfigValues(),
			server.VariablesMap != nil && server.VariablesMap.HasDeployedValues())
		return nil
	}

	// Build content in memory first
	var content strings.Builder
	content.WriteString("[mysqld]\n")

	delta := server.VariablesMap.GetVariables(true)
	var managed map[string]bool
	if cluster != nil {
		managed = cluster.Configurator.TagManagedVariables()
	}
	inDelta := make(map[string]bool, len(delta))
	for _, v := range delta {
		inDelta[cnfVarKey(v.VariableName)] = true
	}
	pending := server.pendingTagFilter(inDelta)
	for _, v := range delta {
		// a variable of a tag added or dropped since the server started: the generated value is
		// the one to come, never the old deployed one (srv_cnf_pending_tag.go)
		if pending[cnfVarKey(v.VariableName)] {
			continue
		}
		// Never write a line from an empty/malformed name: it would become a fatal bare
		// "loose_=" that stops mariadbd from starting (#2278).
		if !config.IsValidConfigVarName(v.VariableName) {
			if cluster != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
					"Delta of %s: skipping invalid variable name %q (would emit a fatal bare loose_= line, #2278)", server.URL, v.VariableName)
			}
			continue
		}
		// A variable of replication-manager's own tag rulesets that the generated config
		// no longer carries is a pending tag change (a dropped tag still deployed until
		// the restart): preserving it would bring the dropped tag back at every start
		// (#1976). Explicit preservation goes through 01_preserved.cnf.
		if v.Config == nil && managed[strings.ToLower(v.VariableName)] {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg,
				"Delta of %s: %s not kept, a tag ruleset renders it and the generated config no longer does (preserve it in 01_preserved.cnf to keep it)", server.URL, v.VariableName)
			continue
		}
		// A per-start Galera variable is never a delta: a bootstrap node's gcomm:// kept here
		// made every later start bootstrap a new cluster (#2350)
		if config.IsGaleraPerStartVariable(v.VariableName) {
			continue
		}
		// Skip variables that have preservation status set
		// These are handled by 01_preserved.cnf or 03_agreed.cnf
		if v.Preserved != nil {
			continue
		}
		// Skip variables marked as dropped (removed in newer version, acknowledged by user)
		if v.Dropped {
			continue
		}

		// Runtime fallback is intentionally disabled here. Delta files only persist
		// deployed values that differ from config and are not preserved.
		deltaLine := strings.TrimSpace(v.PrintDeployedDelta())
		if deltaLine == "" {
			continue
		}

		// Add origin comment and prefix with loose_ for deprecated variables
		if v.Config == nil {
			content.WriteString("# delta:no-config\n")
			if !strings.HasPrefix(deltaLine, "loose_") && !strings.HasPrefix(deltaLine, "loose-") {
				deltaLine = "loose_" + deltaLine
			}
		} else {
			content.WriteString("# delta:value-differs\n")
		}

		content.WriteString(deltaLine + "\n")
	}

	// Write atomically
	if err := atomicWriteFile(deltapath, []byte(content.String()), 0644); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error writing file %s: %s", deltapath, err)
		return err
	}

	return nil
}

func (server *ServerMonitor) WipeDeltaConfig() {
	deltapath := filepath.Join(server.Datadir, "02_delta.cnf")
	if err := os.Remove(deltapath); err != nil && !errors.Is(err, os.ErrNotExist) {
		server.ClusterGroup.LogModulePrintf(server.ClusterGroup.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
			"Failed to remove delta config %s: %s", deltapath, err)
	}
}

// atomicWriteFile writes data to a file atomically by writing to a temp file first,
// then renaming it to the target path. This prevents partial writes and corruption.
func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	// Create temp file in the same directory to ensure same filesystem
	dir := filepath.Dir(path)
	tmpfile, err := os.CreateTemp(dir, ".tmp-*.cnf")
	if err != nil {
		return fmt.Errorf("failed to create temp file: %w", err)
	}
	tmpPath := tmpfile.Name()

	// Clean up temp file on error
	defer func() {
		if tmpfile != nil {
			tmpfile.Close()
			os.Remove(tmpPath)
		}
	}()

	// Write data to temp file
	if _, err := tmpfile.Write(data); err != nil {
		return fmt.Errorf("failed to write to temp file: %w", err)
	}

	// Sync to ensure data is written to disk
	if err := tmpfile.Sync(); err != nil {
		return fmt.Errorf("failed to sync temp file: %w", err)
	}

	// Close the temp file
	if err := tmpfile.Close(); err != nil {
		return fmt.Errorf("failed to close temp file: %w", err)
	}
	tmpfile = nil // Mark as closed for defer cleanup

	// Set permissions
	if err := os.Chmod(tmpPath, perm); err != nil {
		return fmt.Errorf("failed to set permissions: %w", err)
	}

	// Atomic rename
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("failed to rename temp file: %w", err)
	}

	return nil
}

func (server *ServerMonitor) WritePreservedVariables() error {
	cluster := server.ClusterGroup
	preservepath := filepath.Join(server.Datadir, "01_preserved.cnf")
	agreedpath := filepath.Join(server.Datadir, "03_agreed.cnf")

	// Build content for both files in memory
	// the cluster-level values first: whatever changed the server's values since its last read (an
	// agreed value, an unknown marker) never keeps a cluster value out of 01_preserved.cnf
	server.mergeClusterPreserved()

	var preservedContent strings.Builder
	var agreedContent strings.Builder
	preservedContent.WriteString("[mysqld]\n")
	agreedContent.WriteString("[mysqld]\n")

	for key, v := range server.VariablesMap.ToNewMap() {
		// Never write a line from an empty/malformed key: it would become a fatal bare
		// "loose_=" that stops mariadbd from starting (#2278).
		if !config.IsValidConfigVarName(key) {
			if cluster != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
					"Preserved variables of %s: skipping invalid key %q (would emit a fatal bare loose_= line, #2278)", server.URL, key)
			}
			continue
		}
		if v.PreservedSource == "unknown-variable" && v.Runtime != nil {
			// marked unknown before the server reported it (the marker is read before the first
			// runtime values): the running server knows it, so it is no unknown variable and
			// the marker's agreed value is dropped
			v.Preserved = nil
			v.PreservedSource = ""
		}
		if v.Preserved != nil {
			// Prefix with loose_ if the variable has no config counterpart, or the server does not
			// report it (its runtime value unknown: a plugin not loaded, performance_schema off, an
			// unknown-variable marker): a bare name of a variable mariadbd does not know stops it
			// at its start ("unknown variable", a test child 07/12); loose_ on a known one is read
			// as the variable itself
			varKey := key
			if (v.Config == nil || v.Runtime == nil || (v.PreservedSource == "unknown-variable" && v.Runtime == nil)) && !strings.HasPrefix(key, "loose_") && !strings.HasPrefix(key, "loose-") {
				varKey = "loose_" + key
			}
			// a cluster preserve stays a preserve even when the configurator gives the same value:
			// it is never written as an agreed value (the server's own values keep the rule of
			// IsPreserved: an agreed value read back is not an explicit preserve)
			explicit := v.PreservedSource == "cluster-level"
			if v.IsPreserved() || explicit {
				// Determine origin comment for preserved variables
				source := v.PreservedSource
				if source == "" {
					source = "unknown"
				}
				preservedContent.WriteString(fmt.Sprintf("# preserved:%s\n", source))
				preservedContent.WriteString(fmt.Sprintf("%s=%s\n", varKey, v.Preserved.String()))
			} else {
				// Agreed variables — use specific comment for unknown variables
				if v.PreservedSource == "unknown-variable" {
					agreedContent.WriteString("# agreed:unknown-variable\n")
				} else {
					agreedContent.WriteString("# agreed:accepted\n")
				}
				agreedContent.WriteString(fmt.Sprintf("%s=%s\n", varKey, v.Preserved.String()))
			}
		}
		// Write dropped variables as commented lines in agreed.cnf
		if v.Dropped {
			agreedContent.WriteString(fmt.Sprintf("# agreed:dropped\n"))
			agreedContent.WriteString(fmt.Sprintf("# %s (removed in newer version)\n", key))
		}
	}

	// Persist dropped variables so the state survives restarts
	droppedpath := filepath.Join(server.Datadir, "dropped_variables.json")
	var droppedVars []string
	for key, v := range server.VariablesMap.ToNewMap() {
		// An invalid/empty key must not be persisted either, so the poisoned state does
		// not survive restarts (#2278).
		if v.Dropped && config.IsValidConfigVarName(key) {
			droppedVars = append(droppedVars, key)
		}
	}
	if len(droppedVars) > 0 {
		if data, err := json.Marshal(droppedVars); err == nil {
			atomicWriteFile(droppedpath, data, 0644)
		}
	} else {
		os.Remove(droppedpath)
	}

	// Write both files atomically
	if err := atomicWriteFile(agreedpath, []byte(agreedContent.String()), 0644); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error writing file %s: %s", agreedpath, err)
		return err
	}

	if err := atomicWriteFile(preservepath, []byte(preservedContent.String()), 0644); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error writing file %s: %s", preservepath, err)
		return err
	}

	return nil
}

// SetVariablePreserved marks a variable difference as "preserved" (keep deployed value)
func (server *ServerMonitor) SetVariablePreserved(variableName string) error {
	cluster := server.ClusterGroup

	varState, exists := server.VariablesMap.ToNewMap()[strings.ToLower(variableName)]
	if !exists {
		return fmt.Errorf("variable %s not found", variableName)
	}

	// Set preserved to deployed value to keep current deployed value
	if varState.Deployed != nil {
		varState.Preserved = varState.Deployed
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
			"Variable %s marked as preserved with value: %s", variableName, varState.Deployed.String())
	} else {
		return fmt.Errorf("variable %s has no deployed value", variableName)
	}

	// Write preserved variables and refresh delta to remove this entry
	if err := server.WritePreservedVariables(); err != nil {
		return err
	}
	return server.WriteDeltaVariables()
}

// SetVariableCustomPreserved sets a custom preserved value for a variable
// This allows DBAs to manually override variable values like in my.cnf
func (server *ServerMonitor) SetVariableCustomPreserved(variableName string, customValue string) error {
	cluster := server.ClusterGroup

	varState, exists := server.VariablesMap.ToNewMap()[strings.ToLower(variableName)]
	if !exists {
		return fmt.Errorf("variable %s not found", variableName)
	}

	// Create a new variable value from the custom string
	// Determine the type based on the existing value type
	var newValue config.VariableValue

	switch varState.Config.(type) {
	case config.MapValue:
		// For map values (like optimizer_switch, performance_schema_instrument)
		mv := make(config.MapValue)
		mv.Set(customValue)
		newValue = mv
	case *config.SliceValue:
		// For slice values
		sv := &config.SliceValue{}
		sv.Set(customValue)
		newValue = sv
	case *config.SingleValue:
		// For simple string values
		singleVal := config.SingleValue(customValue)
		newValue = &singleVal
	default:
		// Default to single value
		singleVal := config.SingleValue(customValue)
		newValue = &singleVal
	}

	varState.Preserved = newValue
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"Variable %s set to custom preserved value: %s", variableName, customValue)

	// Write preserved variables to files
	return server.WritePreservedVariables()
}

// SetVariableAccepted marks a variable difference as "accepted" (use config value).
// If the variable has no config value (e.g. removed in a newer version), it is
// marked as dropped so it no longer appears in the delta.
func (server *ServerMonitor) SetVariableAccepted(variableName string) error {
	cluster := server.ClusterGroup

	varState, exists := server.VariablesMap.ToNewMap()[strings.ToLower(variableName)]
	if !exists {
		return fmt.Errorf("variable %s not found", variableName)
	}

	if varState.Config != nil {
		// Accept the config value
		varState.Preserved = varState.Config
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
			"Variable %s marked as accepted with value: %s", variableName, varState.Config.String())
	} else {
		// Variable has no config value (removed in newer version) — mark as dropped
		varState.Dropped = true
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
			"Variable %s marked as dropped (no config value — removed in newer version)", variableName)
	}

	// Write preserved variables and refresh delta
	if err := server.WritePreservedVariables(); err != nil {
		return err
	}
	return server.WriteDeltaVariables()
}

// ClearVariablePreservation removes preservation status from a variable
func (server *ServerMonitor) ClearVariablePreservation(variableName string) error {
	cluster := server.ClusterGroup

	varState, exists := server.VariablesMap.ToNewMap()[strings.ToLower(variableName)]
	if !exists {
		return fmt.Errorf("variable %s not found", variableName)
	}

	varState.Preserved = nil
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"Variable %s preservation cleared", variableName)

	// Write preserved variables and refresh delta
	if err := server.WritePreservedVariables(); err != nil {
		return err
	}
	return server.WriteDeltaVariables()
}

// unknownConfigVariables are the options this server's config check (dbjobs, mariadbd --help
// --verbose) found unknown and the running server does not report either (normalized names): the
// single-file configuration leaves them out (#1495). Nil before a first check.
func (server *ServerMonitor) unknownConfigVariables() map[string]bool {
	out := map[string]bool{}
	server.VariablesMap.Callback(func(key string, v *config.VariableState) bool {
		if v != nil && v.PreservedSource == "unknown-variable" && v.Runtime == nil {
			out[config.NormalizeConfigVarName(strings.ToLower(key))] = true
		}
		return true
	})
	return out
}
