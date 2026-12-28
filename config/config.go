// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package config

import (
	"bytes"
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"path/filepath"
	"regexp"
	"slices"

	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	masker "github.com/ggwhite/go-masker"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	git_obj "github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	git_https "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/signal18/replication-manager/share"
	"github.com/signal18/replication-manager/utils/crypto"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/githelper"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/sirupsen/logrus"
	log "github.com/sirupsen/logrus"

	"github.com/spf13/viper"
)

type Config struct {
	Version                                  string                       `mapstructure:"-" toml:"-" json:"version"`
	FullVersion                              string                       `mapstructure:"-" toml:"-" json:"fullVersion"`
	GoOS                                     string                       `mapstructure:"goos" toml:"-" json:"goOS"`
	GoArch                                   string                       `mapstructure:"goarch" toml:"-" json:"goArch"`
	WithTarball                              string                       `mapstructure:"-" toml:"-" json:"withTarball"`
	WithEmbed                                string                       `mapstructure:"-" toml:"-" json:"withEmbed"`
	InstallProfile                           string                       `mapstructure:"-" toml:"-" json:"installProfile"` // osc|tst|pro, resolved at start, not a key (#2444)
	InstallLayout                            string                       `mapstructure:"-" toml:"-" json:"installLayout"`  // package|tarball|embed, resolved at start, not a key (#2444)
	MemProfile                               string                       `mapstructure:"-" toml:"-" json:"-"`
	Include                                  string                       `mapstructure:"include" toml:"-" json:"-"`
	MonitoringSystemUser                     string                       `scope:"server" mapstructure:"user" toml:"-" json:"-"`
	BaseDir                                  string                       `scope:"server" mapstructure:"monitoring-basedir" toml:"monitoring-basedir" json:"monitoringBasedir"`
	WorkingDir                               string                       `scope:"server" mapstructure:"monitoring-datadir" toml:"monitoring-datadir" json:"monitoringDatadir"`
	ShareDir                                 string                       `mapstructure:"monitoring-sharedir" toml:"monitoring-sharedir" json:"monitoringSharedir"`
	PluginSigningPublicKey                   string                       `scope:"server" mapstructure:"plugin-signing-public-key" toml:"plugin-signing-public-key" json:"pluginSigningPublicKey"`
	PluginUpgrade                            string                       `scope:"server" mapstructure:"plugin-upgrade" toml:"plugin-upgrade" json:"pluginUpgrade"`
	ConfDir                                  string                       `scope:"server" mapstructure:"monitoring-confdir" toml:"monitoring-confdir" json:"monitoringConfdir"`
	ConfDirBackup                            string                       `scope:"server" mapstructure:"monitoring-confdir-backup" toml:"monitoring-confdir-backup" json:"monitoringConfdirBackup"`
	ConfDirExtra                             string                       `scope:"server" mapstructure:"monitoring-confdir-extra" toml:"monitoring-confdir-extra" json:"monitoringConfdirExtra"`
	ConfRewrite                              bool                         `scope:"server" mapstructure:"monitoring-save-config" toml:"monitoring-save-config" json:"monitoringSaveConfig"`
	ConfRestoreOnStart                       bool                         `scope:"server" mapstructure:"monitoring-restore-config-on-start"  toml:"monitoring-restore-config-on-start" json:"monitoringRestoreConfigOnStart"`
	MonitoringMergeConfigOnStart             bool                         `scope:"server" mapstructure:"monitoring-merge-config-on-start"  toml:"monitoring-merge-config-on-start" json:"monitoringMergeConfigOnStart"`
	MonitoringSSLCert                        string                       `scope:"server" mapstructure:"monitoring-ssl-cert" toml:"monitoring-ssl-cert" json:"monitoringSSLCert"`
	MonitoringSSLKey                         string                       `scope:"server" mapstructure:"monitoring-ssl-key" toml:"monitoring-ssl-key" json:"monitoringSSLKey"`
	MonitoringKeyPath                        string                       `scope:"server" mapstructure:"monitoring-key-path" toml:"monitoring-key-path" json:"monitoringKeyPath"`
	MonitoringKeyPathGitOverwrite            bool                         `scope:"server" mapstructure:"monitoring-key-path-git-overwrite" toml:"monitoring-key-path-git-overwrite" json:"monitoringKeyPathGitOverwrite"`
	MonitoringSecretVersioning               bool                         `mapstructure:"monitoring-secret-versioning" toml:"monitoring-secret-versioning" json:"monitoringSecretVersioning"`
	MonitoringEtcCredentialWriter            bool                         `scope:"server" mapstructure:"monitoring-etc-credential-writer" toml:"monitoring-etc-credential-writer" json:"monitoringEtcCredentialWriter"`
	MonitoringSecretVersioningAutoPrune      bool                         `mapstructure:"monitoring-secret-versioning-auto-prune" toml:"monitoring-secret-versioning-auto-prune" json:"monitoringSecretVersioningAutoPrune"`
	MonitoringSecretVersioningKeepLast       int                          `mapstructure:"monitoring-secret-versioning-keep-last" toml:"monitoring-secret-versioning-keep-last" json:"monitoringSecretVersioningKeepLast"`
	MonitoringTicker                         int64                        `mapstructure:"monitoring-ticker" toml:"monitoring-ticker" json:"monitoringTicker"`
	MonitoringResolveServerIP                bool                         `mapstructure:"monitoring-resolve-server-ip" toml:"monitoring-resolve-server-ip" json:"monitoringResolveServerIP"`
	MonitorWaitRetry                         int64                        `mapstructure:"monitoring-wait-retry" toml:"monitoring-wait-retry" json:"monitoringWaitRetry"`
	MonitoringSystemResources                bool                         `mapstructure:"monitoring-system-resources" toml:"monitoring-system-resources" json:"monitoringSystemResources"`
	Socket                                   string                       `mapstructure:"monitoring-socket" toml:"monitoring-socket" json:"monitoringSocket"`
	TunnelHost                               string                       `swaggerignore:"true" mapstructure:"monitoring-tunnel-host" toml:"monitoring-tunnel-host" json:"monitoringTunnelHost"`
	TunnelCredential                         string                       `swaggerignore:"true" secret:"true" mapstructure:"monitoring-tunnel-credential" toml:"monitoring-tunnel-credential" json:"monitoringTunnelCredential"`
	TunnelKeyPath                            string                       `swaggerignore:"true" mapstructure:"monitoring-tunnel-key-path" toml:"monitoring-tunnel-key-path" json:"monitoringTunnelKeyPath"`
	MonitorAddress                           string                       `scope:"server" mapstructure:"monitoring-address" toml:"monitoring-address" json:"monitoringAddress"`
	MonitorWriteHeartbeat                    bool                         `mapstructure:"monitoring-write-heartbeat" toml:"monitoring-write-heartbeat" json:"monitoringWriteHeartbeat"`
	MonitorPause                             bool                         `mapstructure:"monitoring-pause" toml:"monitoring-pause" json:"monitoringPause"`
	MonitorGlobalHeartbeatSupervision        bool                         `scope:"server" mapstructure:"monitoring-global-heartbeat-supervision" toml:"monitoring-global-heartbeat-supervision" json:"monitoringGlobalHeartbeatSupervision"`
	MonitorGlobalHeartbeatStallThreshold     int                          `scope:"server" mapstructure:"monitoring-global-heartbeat-stall-threshold" toml:"monitoring-global-heartbeat-stall-threshold" json:"monitoringGlobalHeartbeatStallThreshold"`
	MonitorWriteHeartbeatCredential          string                       `secret:"true" mapstructure:"monitoring-write-heartbeat-credential" toml:"monitoring-write-heartbeat-credential" json:"monitoringWriteHeartbeatCredential"`
	MonitorVariableDiff                      bool                         `mapstructure:"monitoring-variable-diff" toml:"monitoring-variable-diff" json:"monitoringVariableDiff"`
	MonitorVariableChange                    bool                         `mapstructure:"monitoring-variable-change" toml:"monitoring-variable-change" json:"monitoringVariableChange"`
	MonitorVariableChangeScript              string                       `mapstructure:"monitoring-variable-change-script" toml:"monitoring-variable-change-script" json:"monitoringVariableChangeScript"`
	MonitorVariableChangeIgnore              string                       `mapstructure:"monitoring-variable-change-ignore" toml:"monitoring-variable-change-ignore" json:"monitoringVariableChangeIgnore"`
	MonitorSchemaChange                      bool                         `mapstructure:"monitoring-schema-change" toml:"monitoring-schema-change" json:"monitoringSchemaChange"`
	MonitorSchemaColumns                     bool                         `mapstructure:"monitoring-schema-columns" toml:"monitoring-schema-columns" json:"monitoringSchemaColumns"`
	MonitorSchemaIndexes                     bool                         `mapstructure:"monitoring-schema-indexes" toml:"monitoring-schema-indexes" json:"monitoringSchemaIndexes"`
	MonitorSchemaEvents                      bool                         `mapstructure:"monitoring-schema-events" toml:"monitoring-schema-events" json:"monitoringSchemaEvents"`
	MonitorSchemaEventsPageSize              int                          `mapstructure:"monitoring-schema-events-page-size" toml:"monitoring-schema-events-page-size" json:"monitoringSchemaEventsPageSize"`
	MonitorSchemaEventsMax                   int                          `mapstructure:"monitoring-schema-events-max" toml:"monitoring-schema-events-max" json:"monitoringSchemaEventsMax"`
	MonitorSchemaOnReplicas                  bool                         `mapstructure:"monitoring-schema-on-replicas" toml:"monitoring-schema-on-replicas" json:"monitoringSchemaOnReplicas"`
	MonitorSchemaIgnoreTables                string                       `mapstructure:"monitoring-schema-ignore-tables" toml:"monitoring-schema-ignore-tables" json:"monitoringSchemaIgnoreTables"`
	MonitorSchemaScheduler                   bool                         `mapstructure:"monitoring-schema-scheduler" toml:"monitoring-schema-scheduler" json:"monitoringSchemaScheduler"`
	MonitorSchemaSchedulerCron               string                       `mapstructure:"monitoring-schema-scheduler-cron" toml:"monitoring-schema-scheduler-cron" json:"monitoringSchemaSchedulerCron"`
	MonitorSchemaScanTimeout                 int                          `mapstructure:"monitoring-schema-scan-timeout" toml:"monitoring-schema-scan-timeout" json:"monitoringSchemaScanTimeout"`
	MonitorChecksumScheduler                 bool                         `mapstructure:"monitoring-checksum-scheduler" toml:"monitoring-checksum-scheduler" json:"monitoringChecksumScheduler"`
	MonitorChecksumSchedulerCron             string                       `mapstructure:"monitoring-checksum-scheduler-cron" toml:"monitoring-checksum-scheduler-cron" json:"monitoringChecksumSchedulerCron"`
	MonitorChecksumIgnoreTables              string                       `mapstructure:"monitoring-checksum-ignore-tables" toml:"monitoring-checksum-ingore-tables" json:"monitoringChecksumIngoreTables"`
	MonitorQueryRules                        bool                         `mapstructure:"monitoring-query-rules" toml:"monitoring-query-rules" json:"monitoringQueryRules"`
	MonitorSchemaChangeScript                string                       `mapstructure:"monitoring-schema-change-script" toml:"monitoring-schema-change-script" json:"monitoringSchemaChangeScript"`
	MonitoringAddMonitorScript               string                       `mapstructure:"monitoring-add-monitor-script" toml:"monitoring-add-monitor-script" json:"monitoringAddMonitorScript"`
	MonitoringDropMonitorScript              string                       `mapstructure:"monitoring-drop-monitor-script" toml:"monitoring-drop-monitor-script" json:"monitoringDropMonitorScript"`
	MonitorCheckGrants                       bool                         `mapstructure:"monitoring-check-grants" toml:"monitoring-check-grants" json:"monitoringCheckGrants"`
	MonitorProcessList                       bool                         `mapstructure:"monitoring-processlist" toml:"monitoring-processlist" json:"monitoringProcesslist"`
	MonitorProcessListLimit                  string                       `mapstructure:"monitoring-processlist-limit" toml:"monitoring-processlist-limit" json:"monitoringProcesslistLimit"`
	MonitorProcessListInactive               bool                         `mapstructure:"monitoring-processlist-inactive" toml:"monitoring-processlist-inactive" json:"monitoringProcesslistInactive"`
	MonitorProcessListTransactions           bool                         `mapstructure:"monitoring-processlist-transactions" toml:"monitoring-processlist-transactions" json:"monitoringProcesslistTransactions"`
	MonitorProcessListInformationSchema      bool                         `mapstructure:"monitoring-processlist-information-schema" toml:"monitoring-processlist-information-schema" json:"monitoringProcesslistInformationSchema"`
	MonitorProcessListQueryLength            int                          `mapstructure:"monitoring-processlist-query-length" toml:"monitoring-processlist-query-length" json:"monitoringProcesslistQueryLength"`
	MonitorQueries                           bool                         `mapstructure:"monitoring-queries" toml:"monitoring-queries" json:"monitoringQueries"`
	MonitorPFS                               bool                         `mapstructure:"monitoring-performance-schema" toml:"monitoring-performance-schema" json:"monitoringPerformanceSchema"`
	MonitorPFSInstruments                    bool                         `mapstructure:"monitoring-performance-schema-instruments" toml:"monitoring-performance-schema-instruments" json:"monitoringPerformanceSchemaInstruments"`
	MonitorPFSMutex                          bool                         `mapstructure:"monitoring-performance-schema-mutex" toml:"monitoring-performance-schema-mutex" json:"monitoringPerformanceSchemaMutex"`
	MonitorPFSLatch                          bool                         `mapstructure:"monitoring-performance-schema-latch" toml:"monitoring-performance-schema-latch" json:"monitoringPerformanceSchemaLatch"`
	MonitorPFSMemory                         bool                         `mapstructure:"monitoring-performance-schema-memory" toml:"monitoring-performance-schema-memory" json:"monitoringPerformanceSchemaMemory"`
	MonitorPFSSnapshotRetentionDays          int                          `mapstructure:"monitoring-pfs-snapshot-retention-days" toml:"monitoring-pfs-snapshot-retention-days" json:"monitoringPfsSnapshotRetentionDays"`
	MonitorPFSQueries                        bool                         `mapstructure:"monitoring-performance-schema-queries" toml:"monitoring-performance-schema-queries" json:"monitoringPerformanceSchemaQueries"`
	MonitorPFSQueriesPeriod                  int                          `mapstructure:"monitoring-performance-schema-queries-period" toml:"monitoring-performance-schema-queries-period" json:"monitoringPerformanceSchemaQueriesPeriod"`
	MonitorPFSQueriesInterval                int                          `mapstructure:"monitoring-performance-schema-queries-interval" toml:"monitoring-performance-schema-queries-interval" json:"monitoringPerformanceSchemaQueriesInterval"`
	MonitorPFSQueriesExplain                 bool                         `mapstructure:"monitoring-performance-schema-queries-explain" toml:"monitoring-performance-schema-queries-explain" json:"monitoringPerformanceSchemaQueriesExplain"`
	MonitorPFSQueriesExplainDelay            int                          `mapstructure:"monitoring-performance-schema-queries-explain-delay" toml:"monitoring-performance-schema-queries-explain-delay" json:"monitoringPerformanceSchemaQueriesExplainDelay"`
	MonitorPFSQueriesExplainPurgePeriod      int                          `mapstructure:"monitoring-performance-schema-queries-explain-purge-period" toml:"monitoring-performance-schema-queries-explain-purge-period" json:"monitoringPerformanceSchemaQueriesExplainPurgePeriod"`
	MonitorPlugins                           bool                         `mapstructure:"monitoring-plugins" toml:"monitoring-plugins" json:"monitoringPlugins"`
	MonitorInnoDBStatus                      bool                         `mapstructure:"monitoring-innodb-status" toml:"monitoring-innodb-status" json:"monitoringInnoDBStatus"`
	MonitorLongQueryWithProcess              bool                         `mapstructure:"monitoring-long-query-with-process" toml:"monitoring-long-query-with-process" json:"monitoringLongQueryWithProcess"`
	MonitorLongQueryTime                     int                          `mapstructure:"monitoring-long-query-time" toml:"monitoring-long-query-time" json:"monitoringLongQueryTime"`
	MonitorLongQueryScript                   string                       `mapstructure:"monitoring-long-query-script" toml:"monitoring-long-query-script" json:"monitoringLongQueryScript"`
	MonitorLongQueryWithTable                bool                         `mapstructure:"monitoring-long-query-with-table" toml:"monitoring-long-query-with-table" json:"monitoringLongQueryWithTable"`
	MonitorLongQueryLogLength                int                          `mapstructure:"monitoring-long-query-log-length" toml:"monitoring-long-query-log-length" json:"monitoringLongQueryLogLength"`
	MonitorErrorLogLength                    int                          `mapstructure:"monitoring-error-log-length" toml:"monitoring-error-log-length" json:"monitoringErrorLogLength"`
	MonitorSqlErrorLogLength                 int                          `mapstructure:"monitoring-sql-error-log-length" toml:"monitoring-sql-error-log-length" json:"monitoringSqlErrorLogLength"`
	MonitorAuditLogLength                    int                          `mapstructure:"monitoring-audit-log-length" toml:"monitoring-audit-log-length" json:"monitoringAuditLogLength"`
	MonitorBinlogEventLogLength              int                          `mapstructure:"monitoring-binlog-event-log-length" toml:"monitoring-binlog-event-log-length" json:"monitoringBinlogEventLogLength"`
	MonitorCapture                           bool                         `mapstructure:"monitoring-capture" toml:"monitoring-capture" json:"monitoringCapture"`
	MonitorCaptureFileKeep                   int                          `mapstructure:"monitoring-capture-file-keep" toml:"monitoring-capture-file-keep" json:"monitoringCaptureFileKeep"`
	MonitorDiskUsage                         bool                         `mapstructure:"monitoring-disk-usage" toml:"monitoring-disk-usage" json:"monitoringDiskUsage"`
	MonitorDiskUsagePct                      int                          `mapstructure:"monitoring-disk-usage-pct" toml:"monitoring-disk-usage-pct" json:"monitoringDiskUsagePct"`
	MonitorCaptureTrigger                    string                       `mapstructure:"monitoring-capture-trigger" toml:"monitoring-capture-trigger" json:"monitoringCaptureTrigger"`
	MonitorIgnoreErrors                      string                       `mapstructure:"monitoring-ignore-errors" toml:"monitoring-ignore-errors" json:"monitoringIgnoreErrors"`
	MonitorTenant                            string                       `mapstructure:"monitoring-tenant" toml:"monitoring-tenant" json:"monitoringTenant"`
	MonitoringAlertTrigger                   string                       `mapstructure:"monitoring-alert-trigger" toml:"monitoring-alert-trigger" json:"monitoringAlertTrigger"`
	MonitoringQueryTimeout                   int                          `mapstructure:"monitoring-query-timeout" toml:"monitoring-query-timeout" json:"monitoringQueryTimeout"`
	MonitoringOpenStateScript                string                       `mapstructure:"monitoring-open-state-script" toml:"monitoring-open-state-script" json:"monitoringOpenStateScript"`
	MonitoringCloseStateScript               string                       `mapstructure:"monitoring-close-state-script" toml:"monitoring-close-state-script" json:"monitoringCloseStateScript"`
	SSTWaitRetryDelay                        int                          `mapstructure:"sst-wait-retry-delay" toml:"sst-wait-retry-delay" json:"sstWaitRetryDelay"`
	SSTWaitMaxLoop                           int                          `mapstructure:"sst-wait-max-loop" toml:"sst-wait-max-loop" json:"sstWaitMaxLoop"`
	Interactive                              bool                         `mapstructure:"interactive" toml:"-" json:"interactive"`
	Verbose                                  bool                         `mapstructure:"verbose" toml:"verbose" json:"verbose"`
	LogFile                                  string                       `scope:"server" mapstructure:"log-file" toml:"log-file" json:"logFile"`
	LogFileLevel                             int                          `scope:"server" mapstructure:"log-level-file" toml:"log-level-file" json:"logFileLevel"`
	LogSyslog                                bool                         `scope:"server" mapstructure:"log-syslog" toml:"log-syslog" json:"logSyslog"`
	LogLevel                                 int                          `mapstructure:"log-level" toml:"log-level" json:"logLevel"`
	LogRotateMaxSize                         int                          `mapstructure:"log-rotate-max-size" toml:"log-rotate-max-size" json:"logRotateMaxSize"`
	LogRotateMaxBackup                       int                          `mapstructure:"log-rotate-max-backup" toml:"log-rotate-max-backup" json:"logRotateMaxBackup"`
	LogRotateMaxAge                          int                          `mapstructure:"log-rotate-max-age" toml:"log-rotate-max-age" json:"logRotateMaxAge"`
	LogHistoryEnable                         bool                         `scope:"server" mapstructure:"log-history-enable" toml:"log-history-enable" json:"logHistoryEnable"`
	LogHistoryMaxScanBytes                   int                          `scope:"server" mapstructure:"log-history-max-scan-bytes" toml:"log-history-max-scan-bytes" json:"logHistoryMaxScanBytes"`
	LogHistoryMaxLines                       int                          `scope:"server" mapstructure:"log-history-max-lines" toml:"log-history-max-lines" json:"logHistoryMaxLines"`
	LogHistoryMaxFiles                       int                          `scope:"server" mapstructure:"log-history-max-files" toml:"log-history-max-files" json:"logHistoryMaxFiles"`
	DBLogRotate                              bool                         `mapstructure:"db-log-rotate" toml:"db-log-rotate" json:"dbLogRotate"`
	DBLogOnBackupStorage                     bool                         `mapstructure:"db-log-on-backup-storage" toml:"db-log-on-backup-storage" json:"dbLogOnBackupStorage"`
	DBLogRotateMaxSize                       int                          `mapstructure:"db-log-rotate-max-size" toml:"db-log-rotate-max-size" json:"dbLogRotateMaxSize"`
	DBLogRotateMaxBackup                     int                          `mapstructure:"db-log-rotate-max-backup" toml:"db-log-rotate-max-backup" json:"dbLogRotateMaxBackup"`
	DBLogRotateMaxAge                        int                          `mapstructure:"db-log-rotate-max-age" toml:"db-log-rotate-max-age" json:"dbLogRotateMaxAge"`
	LogTask                                  bool                         `mapstructure:"log-task" toml:"log-task" json:"logTask"`
	LogTaskLevel                             int                          `mapstructure:"log-level-task" toml:"log-level-task" json:"logTaskLevel"`
	LogSST                                   bool                         `mapstructure:"log-sst" toml:"log-sst" json:"logSst"`                  // internal replication-manager sst
	LogSSTLevel                              int                          `mapstructure:"log-level-sst" toml:"log-level-sst" json:"logSstLevel"` // internal replication-manager sst
	SSTSendBuffer                            int                          `mapstructure:"sst-send-buffer" toml:"sst-send-buffer" json:"sstSendBuffer"`
	LogHeartbeat                             bool                         `scope:"server" mapstructure:"log-heartbeat" toml:"log-heartbeat" json:"logHeartbeat"`
	LogHeartbeatLevel                        int                          `scope:"server" mapstructure:"log-level-heartbeat" toml:"log-level-heartbeat" json:"logHeartbeatLevel"`
	LogSQLInMonitoring                       bool                         `mapstructure:"log-sql-in-monitoring"  toml:"log-sql-in-monitoring" json:"logSqlInMonitoring"`
	LogSQLLevel                              int                          `mapstructure:"log-level-sql"  toml:"log-level-sql" json:"logSqlLevel"`
	LogAppLevel                              int                          `mapstructure:"log-level-app"  toml:"log-level-app" json:"logAppLevel"`
	LogWriterElection                        bool                         `mapstructure:"log-writer-election"  toml:"log-writer-election" json:"logWriterElection"`
	LogWriterElectionLevel                   int                          `mapstructure:"log-level-writer-election"  toml:"log-level-writer-election" json:"logWriterElectionLevel"`
	LogGit                                   bool                         `scope:"server" mapstructure:"log-git" toml:"log-git" json:"logGit"`
	LogGitLevel                              int                          `scope:"server" mapstructure:"log-level-git" toml:"log-level-git" json:"logGitLevel"`
	LogConfigLoad                            bool                         `mapstructure:"log-config-load" toml:"log-config-load" json:"logConfigLoad"`
	LogConfigLoadLevel                       int                          `mapstructure:"log-level-config-load" toml:"log-level-config-load" json:"logConfigLoadLevel"`
	LogBackupStream                          bool                         `mapstructure:"log-backup-stream" toml:"log-backup-stream" json:"logBackupStream"`
	LogBackupStreamLevel                     int                          `mapstructure:"log-level-backup-stream" toml:"log-level-backup-stream" json:"logBackupStreamLevel"`
	LogOrchestrator                          bool                         `mapstructure:"log-orchestrator" toml:"log-orchestrator" json:"logOrchestrator"`
	LogOrchestratorLevel                     int                          `mapstructure:"log-level-orchestrator" toml:"log-level-orchestrator" json:"logOrchestratorLevel"`
	LogTopology                              bool                         `mapstructure:"log-topology" toml:"log-topology" json:"logTopology"`
	LogTopologyLevel                         int                          `mapstructure:"log-level-topology" toml:"log-level-topology" json:"logTopologyLevel"`
	LogProxy                                 bool                         `mapstructure:"log-proxy" toml:"log-proxy" json:"logProxy"`
	LogProxyLevel                            int                          `mapstructure:"log-level-proxy" toml:"log-level-proxy" json:"logProxyLevel"`
	LogGraphite                              bool                         `mapstructure:"log-graphite" toml:"log-graphite" json:"logGraphite"`
	LogGraphiteLevel                         int                          `mapstructure:"log-level-graphite" toml:"log-level-graphite" json:"logGraphiteLevel"`
	LogBinlogPurge                           bool                         `mapstructure:"log-binlog-purge" toml:"log-binlog-purge" json:"logBinlogPurge"`
	LogBinlogPurgeLevel                      int                          `mapstructure:"log-level-binlog-purge" toml:"log-level-binlog-purge" json:"logBinlogPurgeLevel"`
	LogResticLevel                           int                          `mapstructure:"log-level-restic" toml:"log-level-restic" json:"logResticLevel"`
	LogMailerLevel                           int                          `mapstructure:"log-level-mailer" toml:"log-level-mailer" json:"logMailerLevel"`
	LogSupport                               bool                         `scope:"server" mapstructure:"log-support" toml:"log-support" json:"logSupport"`
	LogSupportLevel                          int                          `scope:"server" mapstructure:"log-level-support" toml:"log-level-support" json:"logSupportLevel"`
	LogExternalScript                        bool                         `mapstructure:"log-external-script" toml:"log-external-script" json:"ExternalScript"`
	LogExternalScriptLevel                   int                          `mapstructure:"log-level-external-script" toml:"log-level-external-script" json:"logExternalScriptLevel"`
	LogStatsLevel                            int                          `scope:"server" mapstructure:"log-level-stats" toml:"log-level-stats" json:"logStatsLevel"`
	LogLevelDatabaseErrors                   int                          `mapstructure:"log-level-database-errors" toml:"log-level-database-errors" json:"logLevelDatabaseErrors"`
	LogLevelDatabaseSqlErrors                int                          `mapstructure:"log-level-database-sql-errors" toml:"log-level-database-sql-errors" json:"logLevelDatabaseSqlErrors"`
	LogLevelDatabaseSlowquery                int                          `mapstructure:"log-level-database-slowquery" toml:"log-level-database-slowquery" json:"logLevelDatabaseSlowquery"`
	LogLevelDatabaseOptimize                 int                          `mapstructure:"log-level-database-optimize" toml:"log-level-database-optimize" json:"logLevelDatabaseOptimize"`
	LogLevelDatabaseAudit                    int                          `mapstructure:"log-level-database-audit" toml:"log-level-database-audit" json:"logLevelDatabaseAudit"`
	LogArbitration                           bool                         `mapstructure:"log-arbitration" toml:"log-arbitration" json:"logArbitration"`
	LogArbitrationLevel                      int                          `mapstructure:"log-level-arbitration" toml:"log-level-arbitration" json:"logArbitrationLevel"`
	LogPlugin                                bool                         `mapstructure:"log-plugin" toml:"log-plugin" json:"logPlugin"`
	MonitorBinlogEvents                      bool                         `mapstructure:"monitoring-binlog-events" toml:"monitoring-binlog-events" json:"monitoringBinlogEvents"`
	MonitoringLogAPILogin                    bool                         `scope:"server" mapstructure:"monitoring-log-api-login" toml:"monitoring-log-api-login" json:"monitoringLogApiLogin"`
	MonitoringLogAPILoginSilentUsers         string                       `scope:"server" mapstructure:"monitoring-log-api-login-silent-users" toml:"monitoring-log-api-login-silent-users" json:"monitoringLogApiLoginSilentUsers"`
	LogSecurityLength                        int                          `scope:"server" mapstructure:"log-security-length" toml:"log-security-length" json:"logSecurityLength"`
	LogAPIAccess                             bool                         `scope:"server" mapstructure:"log-api-access" toml:"log-api-access" json:"logApiAccess"`
	LogAPIAccessLength                       int                          `scope:"server" mapstructure:"log-api-access-length" toml:"log-api-access-length" json:"logApiAccessLength"`
	LogPluginLevel                           int                          `mapstructure:"log-level-plugin" toml:"log-level-plugin" json:"logPluginLevel"`
	PluginConfig                             map[string]map[string]string `mapstructure:"plugin-config" toml:"plugin-config" json:"pluginConfig"`
	User                                     string                       `secret:"true" mapstructure:"db-servers-credential" toml:"db-servers-credential" json:"dbServersCredential"`
	Hosts                                    string                       `mapstructure:"db-servers-hosts" toml:"db-servers-hosts" json:"dbServersHosts"`
	HostsAdded                               string                       `mapstructure:"db-servers-hosts-added" toml:"db-servers-hosts-added" json:"dbServersHostsAdded"`
	DbServersChangeStateScript               string                       `mapstructure:"db-servers-state-change-script" toml:"db-servers-state-change-script" json:"dbServersStateChangeScript"`
	HostsDelayed                             string                       `mapstructure:"replication-delayed-hosts" toml:"replication-delayed-hosts" json:"replicationDelayedHosts"`
	HostsDelayedTime                         int                          `mapstructure:"replication-delayed-time" toml:"replication-delayed-time" json:"replicationDelayedTime"`
	DBServersTLSUseGeneratedCertificate      bool                         `mapstructure:"db-servers-tls-use-generated-cert" toml:"db-servers-tls-use-generated-cert" json:"dbServersUseGeneratedCert"`
	DBServersTLSCompleteGeneratedCertificate bool                         `mapstructure:"db-servers-tls-complete-generated-cert" toml:"db-servers-tls-complete-generated-cert" json:"dbServersTlsCompleteGeneratedCert"`
	HostsTLSCA                               string                       `mapstructure:"db-servers-tls-ca-cert" toml:"db-servers-tls-ca-cert" json:"dbServersTlsCaCert"`
	HostsTlsCliKey                           string                       `mapstructure:"db-servers-tls-client-key" toml:"db-servers-tls-client-key" json:"dbServersTlsClientKey"`
	HostsTlsCliCert                          string                       `mapstructure:"db-servers-tls-client-cert" toml:"db-servers-tls-client-cert" json:"dbServersTlsClientCert"`
	HostsTlsSrvKey                           string                       `mapstructure:"db-servers-tls-server-key" toml:"db-servers-tls-server-key" json:"dbServersTlsServerKey"`
	HostsTlsSrvCert                          string                       `mapstructure:"db-servers-tls-server-cert" toml:"db-servers-tls-server-cert" json:"dbServersTlsServerCert"`
	HostsTlsSslMode                          string                       `mapstructure:"db-servers-tls-ssl-mode" toml:"db-servers-tls-ssl-mode" json:"dbServersTlsSslMode"`
	PrefMaster                               string                       `mapstructure:"db-servers-prefered-master" toml:"db-servers-prefered-master" json:"dbServersPreferedMaster"`
	BackupServers                            string                       `mapstructure:"db-servers-backup-hosts" toml:"db-servers-backup-hosts" json:"dbServersBackupHosts"`
	IgnoreSrv                                string                       `mapstructure:"db-servers-ignored-hosts" toml:"db-servers-ignored-hosts" json:"dbServersIgnoredHosts"`
	IgnoreSrvRO                              string                       `mapstructure:"db-servers-ignored-readonly" toml:"db-servers-ignored-readonly" json:"dbServersIgnoredReadonly"`
	MaintenanceSrv                           string                       `mapstructure:"db-servers-maintenance-hosts" toml:"db-servers-maintenance-hosts" json:"dbServersMaintenanceHosts"`
	Timeout                                  int                          `mapstructure:"db-servers-connect-timeout" toml:"db-servers-connect-timeout" json:"dbServersConnectTimeout"`
	ExecTimeout                              int                          `mapstructure:"db-servers-exec-timeout" toml:"db-servers-exec-timeout" json:"dbServersExecTimeout"`
	ReadTimeout                              int                          `mapstructure:"db-servers-read-timeout" toml:"db-servers-read-timeout" json:"dbServersReadTimeout"`
	DNSTimeout                               int                          `mapstructure:"db-servers-dns-timeout" toml:"db-servers-dns-timeout" json:"dbServersDnsTimeout"`
	DbServersMonitorExtraPort                int                          `mapstructure:"db-servers-monitor-extra-port" toml:"db-servers-monitor-extra-port" json:"dbServersMonitorExtraPort"`
	DBServersLocality                        string                       `mapstructure:"db-servers-locality" toml:"db-servers-locality" json:"dbServersLocality"`
	DbServersBindAddress                     string                       `mapstructure:"db-servers-bind-address" toml:"db-servers-bind-address" json:"dbServersBindAddress"`
	PRXServersReadOnMaster                   bool                         `mapstructure:"proxy-servers-read-on-master" toml:"proxy-servers-read-on-master" json:"proxyServersReadOnMaster"`
	PRXServersReadOnMasterNoSlave            bool                         `mapstructure:"proxy-servers-read-on-master-no-slave" toml:"proxy-servers-read-on-master-no-slave" json:"proxyServersReadOnMasterNoSlave"`
	PRXServersBackendCompression             bool                         `mapstructure:"proxy-servers-backend-compression" toml:"proxy-servers-backend-compression" json:"proxyServersBackendCompression"`
	PRXServersBackendMaxReplicationLag       int                          `mapstructure:"proxy-servers-backend-max-replication-lag" toml:"proxy-servers-backend--max-replication-lag" json:"proxyServersBackendMaxReplicationLag"`
	PRXServersBackendMaxConnections          int                          `mapstructure:"proxy-servers-backend-max-connections" toml:"proxy-servers-backend--max-connections" json:"proxyServersBackendMaxConnections"`
	PRXServersChangeStateScript              string                       `mapstructure:"proxy-servers-change-state-script" toml:"proxy-servers-change-state-script" json:"proxyServersChangeStateScript"`
	ClusterHead                              string                       `mapstructure:"cluster-head" toml:"cluster-head" json:"clusterHead"`
	ReplicationMultisourceHeadClusters       string                       `mapstructure:"replication-multisource-head-clusters" toml:"replication-multisource-head-clusters" json:"replicationMultisourceHeadClusters"`
	MasterConnectRetry                       int                          `mapstructure:"replication-master-connect-retry" toml:"replication-master-connect-retry" json:"replicationMasterConnectRetry"`
	MasterRetryCount                         int                          `mapstructure:"replication-master-retry-count" toml:"replication-master-retry-count" json:"replicationMasterRetryCount"`
	RplUser                                  string                       `secret:"true" mapstructure:"replication-credential" toml:"replication-credential" json:"replicationCredential"`
	ReplicationErrorScript                   string                       `mapstructure:"replication-error-script" toml:"replication-error-script" json:"replicationErrorScript"`
	MasterConn                               string                       `mapstructure:"replication-source-name" toml:"replication-source-name" json:"replicationSourceName"`
	ReplicationSSL                           bool                         `mapstructure:"replication-use-ssl" toml:"replication-use-ssl" json:"replicationUseSsl"`
	ReplicationSSLCa                         string                       `mapstructure:"replication-ssl-ca" toml:"replication-ssl-ca" json:"replicationSslCa"`
	ActivePassive                            bool                         `mapstructure:"replication-active-passive" toml:"replication-active-passive" json:"replicationActivePassive"`
	DynamicTopology                          bool                         `mapstructure:"replication-dynamic-topology" toml:"replication-dynamic-topology" json:"replicationDynamicTopology"`
	MultiMasterRing                          bool                         `mapstructure:"replication-multi-master-ring" toml:"replication-multi-master-ring" json:"replicationMultiMasterRing"`
	MultiMasterRingUnsafe                    bool                         `mapstructure:"replication-multi-master-ring-unsafe" toml:"replication-multi-master-ring-unsafe" json:"replicationMultiMasterRingUnsafe"`
	MultiMasterWsrep                         bool                         `mapstructure:"replication-multi-master-wsrep" toml:"replication-multi-master-wsrep" json:"replicationMultiMasterWsrep"`
	MultiMasterGrouprep                      bool                         `mapstructure:"replication-multi-master-grouprep" toml:"replication-multi-master-grouprep" json:"replicationMultiMasterGrouprep"`
	MultiMasterGrouprepPort                  int                          `mapstructure:"replication-multi-master-grouprep-port" toml:"replication-multi-master-grouprep-port" json:"replicationMultiMasterGrouprepPort"`
	MultiMasterWsrepSSTMethod                string                       `mapstructure:"replication-multi-master-wsrep-sst-method" toml:"replication-multi-master-wsrep-sst-method" json:"replicationMultiMasterWsrepSSTMethod"`
	MultiMasterWsrepPort                     int                          `mapstructure:"replication-multi-master-wsrep-port" toml:"replication-multi-master-wsrep-port" json:"replicationMultiMasterWsrepPort"`
	MultiMaster                              bool                         `mapstructure:"replication-multi-master" toml:"replication-multi-master" json:"replicationMultiMaster"`
	MultiMasterConcurrentWrite               bool                         `mapstructure:"replication-multi-master-concurrent-write" toml:"replication-multi-master-concurrent-write" json:"replicationMultiMasterConcurrentWrite"`
	MultiTierSlave                           bool                         `mapstructure:"replication-multi-tier-slave" toml:"replication-multi-tier-slave" json:"replicationMultiTierSlave"`
	MasterSlavePgStream                      bool                         `mapstructure:"replication-master-slave-pg-stream" toml:"replication-master-slave-pg-stream" json:"replicationMasterSlavePgStream"`
	MasterSlavePgLogical                     bool                         `mapstructure:"replication-master-slave-pg-logical" toml:"replication-master-slave-pg-logical" json:"replicationMasterSlavePgLogical"`
	PgLogicalDDLReplication                  bool                         `mapstructure:"replication-pg-logical-ddl" toml:"replication-pg-logical-ddl" json:"replicationPgLogicalDdl"`
	ReplicationNoRelay                       bool                         `mapstructure:"replication-master-slave-never-relay" toml:"replication-master-slave-never-relay" json:"replicationMasterSlaveNeverRelay"`
	ReplicationRestartOnSQLErrorMatch        string                       `mapstructure:"replication-restart-on-sqlerror-match" toml:"replication-restart-on-sqlerror-match" json:"eeplicationRestartOnSqlLErrorMatch"`
	SwitchWaitKill                           int64                        `mapstructure:"switchover-wait-kill" toml:"switchover-wait-kill" json:"switchoverWaitKill"`
	SwitchWaitTrx                            int64                        `mapstructure:"switchover-wait-trx" toml:"switchover-wait-trx" json:"switchoverWaitTrx"`
	SwitchWaitWrite                          int                          `mapstructure:"switchover-wait-write-query" toml:"switchover-wait-write-query" json:"switchoverWaitWriteQuery"`
	SwitchGtidCheck                          bool                         `mapstructure:"switchover-at-equal-gtid" toml:"switchover-at-equal-gtid" json:"switchoverAtEqualGtid"`
	SwitchLowerRelease                       bool                         `mapstructure:"switchover-lower-release" toml:"switchover-lower-release" json:"switchoverLowerRelease"`
	SwitchSync                               bool                         `mapstructure:"switchover-at-sync" toml:"switchover-at-sync" json:"switchoverAtSync"`
	SwitchMaxDelay                           int64                        `mapstructure:"switchover-max-slave-delay" toml:"switchover-max-slave-delay" json:"switchoverMaxSlaveDelay"`
	SwitchSlaveWaitCatch                     bool                         `mapstructure:"switchover-slave-wait-catch" toml:"switchover-slave-wait-catch" json:"switchoverSlaveWaitCatch"`
	SwitchSlaveWaitRouteChange               int                          `mapstructure:"switchover-wait-route-change" toml:"switchover-wait-route-change" json:"switchoverWaitRouteChange"`
	SwitchDecreaseMaxConn                    bool                         `mapstructure:"switchover-decrease-max-conn" toml:"switchover-decrease-max-conn" json:"switchoverDecreaseMaxConn"`
	SwitchDecreaseMaxConnValue               int64                        `mapstructure:"switchover-decrease-max-conn-value" toml:"switchover-decrease-max-conn-value" json:"switchoverDecreaseMaxConnValue"`
	SwitchLockUserOnFreeze                   bool                         `mapstructure:"switchover-lock-user-on-freeze" toml:"switchover-lock-user-on-freeze" json:"switchoverLockUserOnFreeze"`
	SwitchRedirectOnFreeze                   bool                         `mapstructure:"switchover-redirect-on-freeze" toml:"switchover-redirect-on-freeze" json:"switchoverRedirectOnFreeze"`
	FailLimit                                int                          `mapstructure:"failover-limit" toml:"failover-limit" json:"failoverLimit"`
	PreScript                                string                       `mapstructure:"failover-pre-script" toml:"failover-pre-script" json:"failoverPreScript"`
	PostScript                               string                       `mapstructure:"failover-post-script" toml:"failover-post-script" json:"failoverPostScript"`
	ReadOnly                                 bool                         `mapstructure:"failover-readonly-state" toml:"failover-readonly-state" json:"failoverReadOnlyState"`
	FailoverSemiSyncState                    bool                         `mapstructure:"failover-semisync-state" toml:"failover-semisync-state" json:"failoverSemisyncState"`
	FailoverDivergentData                    bool                         `mapstructure:"failover-divergent-data" toml:"failover-divergent-data" json:"failoverDivergentData"`
	SuperReadOnly                            bool                         `mapstructure:"failover-superreadonly-state" toml:"failover-superreadonly-state" json:"failoverSuperReadOnlyState"`
	ArbitrationMinorityFreeze                bool                         `mapstructure:"arbitration-minority-freeze" toml:"arbitration-minority-freeze" json:"arbitrationMinorityFreeze"`
	FailTime                                 int64                        `mapstructure:"failover-time-limit" toml:"failover-time-limit" json:"failoverTimeLimit"`
	FailSync                                 bool                         `mapstructure:"failover-at-sync" toml:"failover-at-sync" json:"failoverAtSync"`
	FailEventScheduler                       bool                         `mapstructure:"failover-event-scheduler" toml:"failover-event-scheduler" json:"failoverEventScheduler"`
	FailEventStatus                          bool                         `mapstructure:"failover-event-status" toml:"failover-event-status" json:"failoverEventStatus"`
	FailRestartUnsafe                        bool                         `mapstructure:"failover-restart-unsafe" toml:"failover-restart-unsafe" json:"failoverRestartUnsafe"`
	FailResetTime                            int64                        `mapstructure:"failcount-reset-time" toml:"failover-reset-time" json:"failoverResetTime"`
	FailMode                                 string                       `mapstructure:"failover-mode" toml:"failover-mode" json:"failoverMode"`
	FailMaxDelay                             int64                        `mapstructure:"failover-max-slave-delay" toml:"failover-max-slave-delay" json:"failoverMaxSlaveDelay"`
	FailoverMdevCheck                        bool                         `mapstructure:"failover-mdev-check" toml:"failover-mdev-check" json:"failoverMdevCheck"`
	FailoverMdevLevel                        string                       `mapstructure:"failover-mdev-level" toml:"failover-mdev-level" json:"failoverMdevLevel"`
	MaxFail                                  int                          `mapstructure:"failover-falsepositive-ping-counter" toml:"failover-falsepositive-ping-counter" json:"failoverFalsePositivePingCounter"`
	CheckFalsePositiveHeartbeat              bool                         `mapstructure:"failover-falsepositive-heartbeat" toml:"failover-falsepositive-heartbeat" json:"failoverFalsePositiveHeartbeat"`
	CheckFalsePositiveMaxscale               bool                         `mapstructure:"failover-falsepositive-maxscale" toml:"failover-falsepositive-maxscale" json:"failoverFalsePositiveMaxscale"`
	CheckFalsePositiveHeartbeatTimeout       int                          `mapstructure:"failover-falsepositive-heartbeat-timeout" toml:"failover-falsepositive-heartbeat-timeout" json:"failoverFalsePositiveHeartbeatTimeout"`
	CheckFalsePositiveMaxscaleTimeout        int                          `mapstructure:"failover-falsepositive-maxscale-timeout" toml:"failover-falsepositive-maxscale-timeout" json:"failoverFalsePositiveMaxscaleTimeout"`
	CheckFalsePositiveExternal               bool                         `mapstructure:"failover-falsepositive-external" toml:"failover-falsepositive-external" json:"failoverFalsePositiveExternal"`
	CheckFalsePositiveExternalPort           int                          `mapstructure:"failover-falsepositive-external-port" toml:"failover-falsepositive-external-port" json:"failoverFalsePositiveExternalPort"`
	FailoverLogFileKeep                      int                          `mapstructure:"failover-log-file-keep" toml:"failover-log-file-keep" json:"failoverLogFileKeep"`
	FailoverSwitchToPrefered                 bool                         `mapstructure:"failover-switch-to-prefered" toml:"failover-switch-to-prefered" json:"failoverSwithToPrefered"`
	DelayStatCapture                         bool                         `mapstructure:"delay-stat-capture" toml:"delay-stat-capture" json:"delayStatCapture"`
	PrintDelayStat                           bool                         `mapstructure:"print-delay-stat" toml:"print-delay-stat" json:"printDelayStat"`
	PrintDelayStatHistory                    bool                         `mapstructure:"print-delay-stat-history" toml:"print-delay-stat-history" json:"printDelayStatHistory"`
	PrintDelayStatInterval                   int                          `mapstructure:"print-delay-stat-interval" toml:"print-delay-stat-interval" json:"printDelayStatInterval"`
	DelayStatRotate                          int                          `mapstructure:"delay-stat-rotate" toml:"delay-stat-rotate" json:"delayStatRotate"`
	FailoverCheckDelayStat                   bool                         `mapstructure:"failover-check-delay-stat" toml:"failover-check-delay-stat" json:"failoverCheckDelayStat"`
	Autorejoin                               bool                         `mapstructure:"autorejoin" toml:"autorejoin" json:"autorejoin"`
	Autoseed                                 bool                         `mapstructure:"autoseed" toml:"autoseed" json:"autoseed"`
	AutorejoinForceRestore                   bool                         `mapstructure:"autorejoin-force-restore" toml:"autorejoin-force-restore" json:"autorejoinForceRestore"`
	AutorejoinFlashback                      bool                         `mapstructure:"autorejoin-flashback" toml:"autorejoin-flashback" json:"autorejoinFlashback"`
	AutorejoinMysqldump                      bool                         `mapstructure:"autorejoin-mysqldump" toml:"autorejoin-mysqldump" json:"autorejoinMysqldump"`
	AutorejoinZFSFlashback                   bool                         `mapstructure:"autorejoin-zfs-flashback" toml:"autorejoin-zfs-flashback" json:"autorejoinZfsFlashback"`
	AutorejoinPhysicalBackup                 bool                         `mapstructure:"autorejoin-physical-backup" toml:"autorejoin-physical-backup" json:"autorejoinPhysicalBackup"`
	AutorejoinLogicalBackup                  bool                         `mapstructure:"autorejoin-logical-backup" toml:"autorejoin-logical-backup" json:"autorejoinLogicalBackup"`
	AutorejoinBackupSelectorLogical          string                       `mapstructure:"autorejoin-backup-selector-logical" toml:"autorejoin-backup-selector-logical" json:"autorejoinBackupSelectorLogical"`
	AutorejoinBackupSelectorPhysical         string                       `mapstructure:"autorejoin-backup-selector-physical" toml:"autorejoin-backup-selector-physical" json:"autorejoinBackupSelectorPhysical"`
	RejoinScript                             string                       `mapstructure:"autorejoin-script" toml:"autorejoin-script" json:"autorejoinScript"`
	AutorejoinBackupBinlog                   bool                         `mapstructure:"autorejoin-backup-binlog" toml:"autorejoin-backup-binlog" json:"autorejoinBackupBinlog"`
	AutorejoinSemisync                       bool                         `mapstructure:"autorejoin-flashback-on-sync" toml:"autorejoin-flashback-on-sync" json:"autorejoinFlashbackOnSync"`
	AutorejoinNoSemisync                     bool                         `mapstructure:"autorejoin-flashback-on-unsync" toml:"autorejoin-flashback-on-unsync" json:"autorejoinFlashbackOnUnsync"`
	AutorejoinAsyncFlashbackDropBinlog       bool                         `mapstructure:"autorejoin-async-flashback-drop-binlog" toml:"autorejoin-async-flashback-drop-binlog" json:"autorejoinAsyncFlashbackDropBinlog"`
	AutorejoinSlavePositionalHeartbeat       bool                         `mapstructure:"autorejoin-slave-positional-heartbeat" toml:"autorejoin-slave-positional-heartbeat" json:"autorejoinSlavePositionalHeartbeat"`
	CheckType                                string                       `mapstructure:"check-type" toml:"check-type" json:"checkType"`
	CheckReplFilter                          bool                         `mapstructure:"check-replication-filters" toml:"check-replication-filters" json:"checkReplicationFilters"`
	CheckBinFilter                           bool                         `mapstructure:"check-binlog-filters" toml:"check-binlog-filters" json:"checkBinlogFilters"`
	CheckBinServerId                         int                          `mapstructure:"check-binlog-server-id" toml:"check-binlog-server-id" json:"checkBinlogServerId"`
	CheckGrants                              bool                         `mapstructure:"check-grants" toml:"check-grants" json:"checkGrants"`
	RplChecks                                bool                         `mapstructure:"check-replication-state" toml:"check-replication-state" json:"checkReplicationState"`
	RplCheckErrantTrx                        bool                         `mapstructure:"check-replication-errant-trx" toml:"check-replication-errant-trx" json:"checkReplicationErrantTrx"`
	ForceSlaveHeartbeat                      bool                         `mapstructure:"force-slave-heartbeat" toml:"force-slave-heartbeat" json:"forceSlaveHeartbeat"`
	ForceSlaveHeartbeatTime                  int                          `mapstructure:"force-slave-heartbeat-time" toml:"force-slave-heartbeat-time" json:"forceSlaveHeartbeatTime"`
	ForceSlaveHeartbeatRetry                 int                          `mapstructure:"force-slave-heartbeat-retry" toml:"force-slave-heartbeat-retry" json:"forceSlaveHeartbeatRetry"`
	ForceSlaveGtid                           bool                         `mapstructure:"force-slave-gtid-mode" toml:"force-slave-gtid-mode" json:"forceSlaveGtidMode"`
	ForceSlaveGtidStrict                     bool                         `mapstructure:"force-slave-gtid-mode-strict" toml:"force-slave-gtid-mode-strict" json:"forceSlaveGtidModeStrict"`
	ForceSlaveNoGtid                         bool                         `mapstructure:"force-slave-no-gtid-mode" toml:"force-slave-no-gtid-mode" json:"forceSlaveNoGtidMode"`
	ForceSlaveIdempotent                     bool                         `mapstructure:"force-slave-idempotent" toml:"force-slave-idempotent" json:"forceSlaveIdempotent"`
	ForceSlaveStrict                         bool                         `mapstructure:"force-slave-strict" toml:"force-slave-strict" json:"forceSlaveStrict"`
	ForceSlaveParallelMode                   string                       `mapstructure:"force-slave-parallel-mode" toml:"force-slave-parallel-mode" json:"forceSlaveParallelMode"`
	ForceSlaveSemisync                       bool                         `mapstructure:"force-slave-semisync" toml:"force-slave-semisync" json:"forceSlaveSemisync"`
	ForceSlaveReadOnly                       bool                         `mapstructure:"force-slave-readonly" toml:"force-slave-readonly" json:"forceSlaveReadonly"`
	ForceBinlogRow                           bool                         `mapstructure:"force-binlog-row" toml:"force-binlog-row" json:"forceBinlogRow"`
	ForceBinlogAnnotate                      bool                         `mapstructure:"force-binlog-annotate" toml:"force-binlog-annotate" json:"forceBinlogAnnotate"`
	ForceBinlogCompress                      bool                         `mapstructure:"force-binlog-compress" toml:"force-binlog-compress" json:"forceBinlogCompress"`
	ForceBinlogSlowqueries                   bool                         `mapstructure:"force-binlog-slowqueries" toml:"force-binlog-slowqueries" json:"forceBinlogSlowqueries"`
	ForceBinlogChecksum                      bool                         `mapstructure:"force-binlog-checksum" toml:"force-binlog-checksum" json:"forceBinlogChecksum"`
	ForceBinlogPurge                         bool                         `mapstructure:"force-binlog-purge" toml:"force-binlog-purge" json:"forceBinlogPurge"`
	ForceBinlogPurgeReplicas                 bool                         `mapstructure:"force-binlog-purge-replicas" toml:"force-binlog-purge-replicas" json:"forceBinlogPurgeReplicas"`
	ForceBinlogPurgeOnRestore                bool                         `mapstructure:"force-binlog-purge-on-restore" toml:"force-binlog-purge-on-restore" json:"forceBinlogPurgeOnRestore"`
	ForceBinlogPurgeTotalSize                int                          `mapstructure:"force-binlog-purge-total-size" toml:"force-binlog-purge-total-size" json:"forceBinlogPurgeTotalSize"`
	ForceBinlogPurgeMinReplica               int                          `mapstructure:"force-binlog-purge-min-replica" toml:"force-binlog-purge-min-replica" json:"forceBinlogPurgeMinReplica"`
	ForceInmemoryBinlogCacheSize             bool                         `mapstructure:"force-inmemory-binlog-cache-size" toml:"force-inmemory-binlog-cache-size" json:"forceInmemoryBinlogCacheSize"`
	ForceDiskRelayLogSizeLimit               bool                         `mapstructure:"force-disk-relaylog-size-limit" toml:"force-disk-relaylog-size-limit" json:"forceDiskRelaylogSizeLimit"`
	ForceDiskRelayLogSizeLimitSize           uint64                       `mapstructure:"force-disk-relaylog-size-limit-size"  toml:"force-disk-relaylog-size-limit-size" json:"forceDiskRelaylogSizeLimitSize"`
	ForceSyncBinlog                          bool                         `mapstructure:"force-sync-binlog" toml:"force-sync-binlog" json:"forceSyncBinlog"`
	ForceSyncInnoDB                          bool                         `mapstructure:"force-sync-innodb" toml:"force-sync-innodb" json:"forceSyncInnodb"`
	ForceNoslaveBehind                       bool                         `mapstructure:"force-noslave-behind" toml:"force-noslave-behind" json:"forceNoslaveBehind"`
	Spider                                   bool                         `mapstructure:"spider" toml:"-" json:"-"`
	BindAddr                                 string                       `scope:"server" mapstructure:"http-bind-address" toml:"http-bind-address" json:"httpBindAdress"`
	HttpPort                                 string                       `scope:"server" mapstructure:"http-port" toml:"http-port" json:"httpPort"`
	HttpServ                                 bool                         `scope:"server" mapstructure:"http-server" toml:"http-server" json:"httpServer"`
	ApiServ                                  bool                         `scope:"server" mapstructure:"api-server" toml:"api-server" json:"apiServer"`
	MCPServ                                  bool                         `scope:"server" mapstructure:"mcp-server" toml:"mcp-server" json:"mcpServer"`
	ApiV3Serv                                bool                         `scope:"server" mapstructure:"api-v3-server" toml:"api-v3-server" json:"apiV3Server"`
	MCPServerAuth                            string                       `scope:"server" mapstructure:"mcp-server-auth" toml:"mcp-server-auth" json:"mcpServerAuth"`
	MCPTransport                             string                       `scope:"server" mapstructure:"mcp-transport" toml:"mcp-transport" json:"mcpTransport"`
	MCPPort                                  string                       `scope:"server" mapstructure:"mcp-port" toml:"mcp-port" json:"mcpPort"`
	MCPBindAddr                              string                       `scope:"server" mapstructure:"mcp-bind-address" toml:"mcp-bind-address" json:"mcpBindAddress"`
	MCPAdvertiseAddr                         string                       `scope:"server" mapstructure:"mcp-advertise-address" toml:"mcp-advertise-address" json:"mcpAdvertiseAddress"`
	MCPAuthEnabled                           bool                         `scope:"server" mapstructure:"mcp-auth-enabled" toml:"mcp-auth-enabled" json:"mcpAuthEnabled"`
	MCPKeepAliveInterval                     int                          `scope:"server" mapstructure:"mcp-keep-alive-interval" toml:"mcp-keep-alive-interval" json:"mcpKeepAliveInterval"`
	AssistantEnabled                         bool                         `scope:"server" mapstructure:"assistant-enabled" toml:"assistant-enabled" json:"assistantEnabled"`
	AssistantLLMProvider                     string                       `scope:"server" mapstructure:"assistant-llm-provider" toml:"assistant-llm-provider" json:"assistantLlmProvider"`
	AssistantLLMEndpoint                     string                       `scope:"server" mapstructure:"assistant-llm-endpoint" toml:"assistant-llm-endpoint" json:"assistantLlmEndpoint"`
	AssistantLLMModel                        string                       `scope:"server" mapstructure:"assistant-llm-model" toml:"assistant-llm-model" json:"assistantLlmModel"`
	AssistantLLMAPIKey                       string                       `secret:"true" scope:"server" mapstructure:"assistant-llm-api-key" toml:"assistant-llm-api-key" json:"-"` // Vigie's external provider key: never in the API's JSON, encrypted when saved (F9), on the plugin's stdin only (F10)
	HttpRoot                                 string                       `scope:"server" mapstructure:"http-root" toml:"http-root" json:"httpRoot"`
	HttpAuth                                 bool                         `scope:"server" mapstructure:"http-auth" toml:"http-auth" json:"httpAuth"`
	HttpUseReact                             bool                         `scope:"server" mapstructure:"http-use-react" toml:"http-use-react" json:"http-use-react"`
	News                                     bool                         `scope:"server" mapstructure:"news" toml:"news" json:"news"`
	HttpBootstrapButton                      bool                         `scope:"server" mapstructure:"http-bootstrap-button" toml:"http-bootstrap-button" json:"httpBootstrapButton"`
	SessionLifeTime                          int                          `scope:"server" mapstructure:"http-session-lifetime" toml:"http-session-lifetime" json:"httpSessionLifetime"`
	HttpRefreshInterval                      int                          `scope:"server" mapstructure:"http-refresh-interval" toml:"http-refresh-interval" json:"httpRefreshInterval"`
	Daemon                                   bool                         `mapstructure:"daemon" toml:"-" json:"-"`
	MailFrom                                 string                       `scope:"server" mapstructure:"mail-from" toml:"mail-from" json:"mailFrom"`
	MailTo                                   string                       `scope:"server" mapstructure:"mail-to" toml:"mail-to" json:"mailTo"`
	MailSMTPAddr                             string                       `scope:"server" mapstructure:"mail-smtp-addr" toml:"mail-smtp-addr" json:"mailSmtpAddr"`
	MailSMTPUser                             string                       `scope:"server" mapstructure:"mail-smtp-user" toml:"mail-smtp-user" json:"mailSmtpUser"`
	MailSMTPPassword                         string                       `secret:"true" scope:"server" mapstructure:"mail-smtp-password" toml:"mail-smtp-password" json:"mailSmtpPassword"`
	MailSMTPTLSSkipVerify                    bool                         `scope:"server" mapstructure:"mail-smtp-tls-skip-verify" toml:"mail-smtp-tls-skip-verify" json:"mailSmtpTlsSkipVerify"`
	MailMaxPool                              int                          `scope:"server" mapstructure:"mail-max-pool" toml:"mail-max-pool" json:"mailMaxPool"`
	MailTimeout                              int                          `scope:"server" mapstructure:"mail-timeout" toml:"mail-timeout" json:"mailTimeout"`
	SlackURL                                 string                       `mapstructure:"alert-slack-url" toml:"alert-slack-url" json:"alertSlackUrl"`
	AlertWebhookAllowedNetworks              string                       `scope:"server" mapstructure:"alert-webhook-allowed-networks" toml:"alert-webhook-allowed-networks" json:"alertWebhookAllowedNetworks"`
	SlackChannel                             string                       `mapstructure:"alert-slack-channel" toml:"alert-slack-channel" json:"alertSlackChannel"`
	SlackUser                                string                       `mapstructure:"alert-slack-user" toml:"alert-slack-user" json:"alertSlackUser"`
	PushoverAppToken                         string                       `secret:"true" mapstructure:"alert-pushover-app-token" toml:"alert-pushover-app-token" json:"alertPushoverAppToken"`
	PushoverUserToken                        string                       `secret:"true" mapstructure:"alert-pushover-user-token" toml:"alert-pushover-user-token" json:"alertPushoverUserToken"`
	TeamsUrl                                 string                       `mapstructure:"alert-teams-url" toml:"alert-teams-url" json:"alertTeamsUrl"`
	TeamsProxyUrl                            string                       `mapstructure:"alert-teams-proxy-url" toml:"alert-teams-proxy-url" json:"alertTeamsProxyUrl"`
	TeamsAlertState                          string                       `mapstructure:"alert-teams-state" toml:"alert-teams-state" json:"alertTeamsState"`
	AlertQueueLimit                          int                          `mapstructure:"alert-queue-limit" toml:"alert-queue-limit" json:"alertQueueLimit"`
	AlertSendTimeout                         int                          `mapstructure:"alert-send-timeout" toml:"alert-send-timeout" json:"alertSendTimeout"`
	AlertScriptTimeout                       int                          `mapstructure:"alert-script-timeout" toml:"alert-script-timeout" json:"alertScriptTimeout"`
	AlertAlertmanager                        bool                         `mapstructure:"alert-alertmanager" toml:"alert-alertmanager" json:"alertAlertmanager"`
	AlertAlertmanagerURL                     string                       `mapstructure:"alert-alertmanager-url" toml:"alert-alertmanager-url" json:"alertAlertmanagerUrl"`
	AlertAlertmanagerUser                    string                       `mapstructure:"alert-alertmanager-user" toml:"alert-alertmanager-user" json:"alertAlertmanagerUser"`
	AlertAlertmanagerPassword                string                       `secret:"true" mapstructure:"alert-alertmanager-password" toml:"alert-alertmanager-password" json:"alertAlertmanagerPassword"`
	AlertAlertmanagerBearerToken             string                       `secret:"true" mapstructure:"alert-alertmanager-bearer-token" toml:"alert-alertmanager-bearer-token" json:"alertAlertmanagerBearerToken"`
	AlertAlertmanagerTLSSkipVerify           bool                         `mapstructure:"alert-alertmanager-tls-skip-verify" toml:"alert-alertmanager-tls-skip-verify" json:"alertAlertmanagerTlsSkipVerify"`
	AlertAlertmanagerTimeout                 int                          `mapstructure:"alert-alertmanager-timeout" toml:"alert-alertmanager-timeout" json:"alertAlertmanagerTimeout"`
	AlertAlertmanagerResendInterval          int                          `mapstructure:"alert-alertmanager-resend-interval" toml:"alert-alertmanager-resend-interval" json:"alertAlertmanagerResendInterval"`
	AlertTelegram                            bool                         `mapstructure:"alert-telegram" toml:"alert-telegram" json:"alertTelegram"`
	AlertTelegramBotToken                    string                       `secret:"true" mapstructure:"alert-telegram-bot-token" toml:"alert-telegram-bot-token" json:"alertTelegramBotToken"`
	AlertTelegramChatID                      string                       `mapstructure:"alert-telegram-chat-id" toml:"alert-telegram-chat-id" json:"alertTelegramChatId"`
	AlertTelegramParseMode                   string                       `mapstructure:"alert-telegram-parse-mode" toml:"alert-telegram-parse-mode" json:"alertTelegramParseMode"`
	AlertTelegramAPIURL                      string                       `mapstructure:"alert-telegram-api-url" toml:"alert-telegram-api-url" json:"alertTelegramApiUrl"`
	AlertTelegramTimeout                     int                          `mapstructure:"alert-telegram-timeout" toml:"alert-telegram-timeout" json:"alertTelegramTimeout"`
	Heartbeat                                bool                         `mapstructure:"heartbeat-table" toml:"heartbeat-table" json:"heartbeatTable"`
	ExtProxyOn                               bool                         `mapstructure:"extproxy" toml:"extproxy" json:"extproxy"`
	ExtProxyVIP                              string                       `mapstructure:"extproxy-address" toml:"extproxy-address" json:"extproxyAddress"`
	MdbsProxyOn                              bool                         `mapstructure:"shardproxy" toml:"shardproxy" json:"shardproxy"`
	MdbsProxyDebug                           bool                         `mapstructure:"shardproxy-debug" toml:"shardproxy-debug" json:"shardproxyDebug"`
	MdbsProxyLogLevel                        int                          `mapstructure:"log-level-shardproxy" toml:"log-level-shardproxy" json:"shardproxyLogLevel"`
	MdbsProxyHosts                           string                       `mapstructure:"shardproxy-servers" toml:"shardproxy-servers" json:"shardproxyServers"`
	MdbsJanitorWeights                       string                       `mapstructure:"shardproxy-janitor-weights" toml:"shardproxy-janitor-weights" json:"shardproxyJanitorWeights"`
	MdbsProxyCredential                      string                       `secret:"true" mapstructure:"shardproxy-credential" toml:"shardproxy-credential" json:"shardproxyCredential"`
	MdbsHostsIPV6                            string                       `mapstructure:"shardproxy-servers-ipv6" toml:"shardproxy-servers-ipv6" json:"shardproxyServers-ipv6"`
	MdbsProxyCopyGrants                      bool                         `mapstructure:"shardproxy-copy-grants" toml:"shardproxy-copy-grants" json:"shardproxyCopyGrants"`
	MdbsProxyLoadSystem                      bool                         `mapstructure:"shardproxy-load-system" toml:"shardproxy-load-system" json:"shardproxyLoadSystem"`
	MdbsUniversalTables                      string                       `mapstructure:"shardproxy-universal-tables" toml:"shardproxy-universal-tables" json:"shardproxyUniversalTables"`
	MdbsIgnoreTables                         string                       `mapstructure:"shardproxy-ignore-tables" toml:"shardproxy-ignore-tables" json:"shardproxyIgnoreTables"`
	MxsOn                                    bool                         `mapstructure:"maxscale" toml:"maxscale" json:"maxscale"`
	MxsDebug                                 bool                         `mapstructure:"maxscale-debug" toml:"maxscale-debug" json:"maxscaleDebug"`
	MxsLogLevel                              int                          `mapstructure:"log-level-maxscale" toml:"log-level-maxscale" json:"maxscaleLogLevel"`
	MxsHost                                  string                       `mapstructure:"maxscale-servers" toml:"maxscale-servers" json:"maxscaleServers"`
	MxsPort                                  string                       `mapstructure:"maxscale-port" toml:"maxscale-port" json:"maxscalePort"`
	MxsUser                                  string                       `mapstructure:"maxscale-user" toml:"maxscale-user" json:"maxscaleUser"`
	MxsPass                                  string                       `secret:"true" mapstructure:"maxscale-pass" toml:"maxscale-pass" json:"maxscalePass"`
	MxsHostsIPV6                             string                       `mapstructure:"maxscale-servers-ipv6" toml:"maxscale-servers-ipv6" json:"maxscaleServers-ipv6"`
	MxsJanitorWeights                        string                       `mapstructure:"maxscale-janitor-weights" toml:"maxscale-janitor-weights" json:"maxscaleJanitorWeights"`
	MxsWritePort                             int                          `mapstructure:"maxscale-write-port" toml:"maxscale-write-port" json:"maxscaleWritePort"`
	MxsReadPort                              int                          `mapstructure:"maxscale-read-port" toml:"maxscale-read-port" json:"maxscaleReadPort"`
	MxsReadWritePort                         int                          `mapstructure:"maxscale-read-write-port" toml:"maxscale-read-write-port" json:"maxscaleReadWritePort"`
	MxsMaxinfoPort                           int                          `mapstructure:"maxscale-maxinfo-port" toml:"maxscale-maxinfo-port" json:"maxscaleMaxinfoPort"`
	MxsBinlogOn                              bool                         `mapstructure:"maxscale-binlog" toml:"maxscale-binlog" json:"maxscaleBinlog"`
	MxsBinlogPort                            int                          `mapstructure:"maxscale-binlog-port" toml:"maxscale-binlog-port" json:"maxscaleBinlogPort"`
	MxsDisableMonitor                        bool                         `mapstructure:"maxscale-disable-monitor" toml:"maxscale-disable-monitor" json:"maxscaleDisableMonitor"`
	MxsGetInfoMethod                         string                       `mapstructure:"maxscale-get-info-method" toml:"maxscale-get-info-method" json:"maxscaleGetInfoMethod"`
	MxsServerMatchPort                       bool                         `mapstructure:"maxscale-server-match-port" toml:"maxscale-server-match-port" json:"maxscaleServerMatchPort"`
	MxsMode                                  string                       `mapstructure:"maxscale-mode" toml:"maxscale-mode" json:"maxscaleMode"`
	MxsRestApi                               bool                         `mapstructure:"maxscale-rest-api" toml:"maxscale-rest-api" json:"maxscaleRestApi"`
	MxsRestPort                              int                          `mapstructure:"maxscale-rest-port" toml:"maxscale-rest-port" json:"maxscaleRestPort"`
	MxsBinaryPath                            string                       `mapstructure:"maxscale-binary-path" toml:"maxscale-binary-path" json:"maxscalemBinaryPath"`
	MyproxyOn                                bool                         `mapstructure:"myproxy" toml:"myproxy" json:"myproxy"`
	MyproxyDebug                             bool                         `mapstructure:"myproxy-debug" toml:"myproxy-debug" json:"myproxyDebug"`
	MyproxyLogLevel                          int                          `mapstructure:"log-level-myproxy" toml:"log-level-myproxy" json:"myproxyLogLevel"`
	MyproxyPort                              int                          `mapstructure:"myproxy-port" toml:"myproxy-port" json:"myproxyPort"`
	MyproxyUser                              string                       `mapstructure:"myproxy-user" toml:"myproxy-user" json:"myproxyUser"`
	MyproxyPassword                          string                       `secret:"true" mapstructure:"myproxy-password" toml:"myproxy-password" json:"myproxyPassword"`
	HaproxyOn                                bool                         `mapstructure:"haproxy" toml:"haproxy" json:"haproxy"`
	HaproxyDebug                             bool                         `mapstructure:"haproxy-debug" toml:"haproxy-debug" json:"haproxyDebug"`
	HaproxyLogLevel                          int                          `mapstructure:"log-level-haproxy" toml:"log-level-haproxy" json:"haproxyLogLevel"`
	HaproxyUser                              string                       `mapstructure:"haproxy-user" toml:"haproxy-user" json:"haproxyUser"`
	HaproxyPassword                          string                       `secret:"true" mapstructure:"haproxy-password" toml:"haproxy-password" json:"haproxyPassword"`
	HaproxyMode                              string                       `mapstructure:"haproxy-mode" toml:"haproxy-mode" json:"haproxyMode"`
	HaproxyHosts                             string                       `mapstructure:"haproxy-servers" toml:"haproxy-servers" json:"haproxyServers"`
	HaproxyJanitorWeights                    string                       `mapstructure:"haproxy-janitor-weights" toml:"haproxy-janitor-weights" json:"haproxyJanitorWeights"`
	HaproxyWritePort                         int                          `mapstructure:"haproxy-write-port" toml:"haproxy-write-port" json:"haproxyWritePort"`
	HaproxyReadPort                          int                          `mapstructure:"haproxy-read-port" toml:"haproxy-read-port" json:"haproxyReadPort"`
	HaproxyStatPort                          int                          `mapstructure:"haproxy-stat-port" toml:"haproxy-stat-port" json:"haproxyStatPort"`
	HaproxyAPIPort                           int                          `mapstructure:"haproxy-api-port" toml:"haproxy-api-port" json:"haproxyAPIPort"`
	HaproxyWriteBindIp                       string                       `mapstructure:"haproxy-ip-write-bind" toml:"haproxy-ip-write-bind" json:"haproxyIpWriteBind"`
	HaproxyReadBindIp                        string                       `mapstructure:"haproxy-ip-read-bind" toml:"haproxy-ip-read-bind" json:"haproxyIpReadBind"`
	HaproxyHostsIPV6                         string                       `mapstructure:"haproxy-servers-ipv6" toml:"haproxy-servers-ipv6" json:"haproxyServers-ipv6"`
	HaproxyBinaryPath                        string                       `mapstructure:"haproxy-binary-path" toml:"haproxy-binary-path" json:"haproxyBinaryPath"`
	HaproxyAPIReadBackend                    string                       `mapstructure:"haproxy-api-read-backend"  toml:"haproxy-api-read-backend" json:"haproxyAPIReadBackend"`
	HaproxyAPIWriteBackend                   string                       `mapstructure:"haproxy-api-write-backend"  toml:"haproxy-api-write-backend" json:"haproxyAPIWriteBackend"`
	HaproxyAPIBootstrapServers               bool                         `mapstructure:"haproxy-api-bootstrap-servers" toml:"haproxy-api-bootstrap-servers" json:"haproxyAPIBootstrapServers"`
	HaproxyStagingPort                       string                       `mapstructure:"haproxy-staging-port"  toml:"haproxy-staging-port" json:"haproxyStagingPort"`
	HaproxyStagingBind                       string                       `mapstructure:"haproxy-staging-bind" toml:"haproxy-staging-bind" json:"haproxyStagingBind"`
	HaproxyStagingBackend                    string                       `mapstructure:"haproxy-staging-backend" toml:"haproxy-staging-backend" json:"haproxyStagingBackend"`
	ProxysqlOn                               bool                         `mapstructure:"proxysql" toml:"proxysql" json:"proxysql"`
	ProxysqlDebug                            bool                         `mapstructure:"proxysql-debug" toml:"proxysql-debug" json:"proxysqlDebug"`
	ProxysqlLogLevel                         int                          `mapstructure:"log-level-proxysql" toml:"log-level-proxysql" json:"proxysqlLogLevel"`
	ProxysqlSaveToDisk                       bool                         `mapstructure:"proxysql-save-to-disk" toml:"proxysql-save-to-disk" json:"proxysqlSaveToDisk"`
	ProxysqlHosts                            string                       `mapstructure:"proxysql-servers" toml:"proxysql-servers" json:"proxysqlServers"`
	ProxysqlHostsIPV6                        string                       `mapstructure:"proxysql-servers-ipv6" toml:"proxysql-servers-ipv6" json:"proxysqlServersIpv6"`
	ProxysqlJanitorWeights                   string                       `mapstructure:"proxysql-janitor-weights" toml:"proxysql-janitor-weights" json:"proxysqlJanitorWeights"`
	ProxysqlPort                             string                       `mapstructure:"proxysql-port" toml:"proxysql-port" json:"proxysqlPort"`
	ProxysqlAdminPort                        string                       `mapstructure:"proxysql-admin-port" toml:"proxysql-admin-port" json:"proxysqlAdminPort"`
	ProxysqlUser                             string                       `secret:"true" mapstructure:"proxysql-user" toml:"proxysql-user" json:"proxysqlUser"`
	ProxysqlPassword                         string                       `secret:"true" mapstructure:"proxysql-password" toml:"proxysql-password" json:"proxysqlPassword"`
	ProxysqlWriterHostgroup                  string                       `mapstructure:"proxysql-writer-hostgroup" toml:"proxysql-writer-hostgroup" json:"proxysqlWriterHostgroup"`
	ProxysqlReaderHostgroup                  string                       `mapstructure:"proxysql-reader-hostgroup" toml:"proxysql-reader-hostgroup" json:"proxysqlReaderHostgroup"`
	ProxysqlCopyGrants                       bool                         `mapstructure:"proxysql-bootstrap-users" toml:"proxysql-bootstrap-users" json:"proxysqlBootstrapUsers"`
	ProxysqlBootstrap                        bool                         `mapstructure:"proxysql-bootstrap" toml:"proxysql-bootstrap" json:"proxysqlBootstrap"`
	ProxysqlBootstrapVariables               bool                         `mapstructure:"proxysql-bootstrap-variables" toml:"proxysql-bootstrap-variables" json:"proxysqlBootstrapVariables"`
	ProxysqlBootstrapHG                      bool                         `mapstructure:"proxysql-bootstrap-hostgroups" toml:"proxysql-bootstrap-hostgroups" json:"proxysqlBootstrapHostgroups"`
	ProxysqlBootstrapQueryRules              bool                         `mapstructure:"proxysql-bootstrap-query-rules" toml:"proxysql-bootstrap-query-rules" json:"proxysqlBootstrapQueryRules"`
	ProxysqlMultiplexing                     bool                         `mapstructure:"proxysql-multiplexing" toml:"proxysql-multiplexing" json:"proxysqlMultiplexing"`
	ProxysqlBinaryPath                       string                       `mapstructure:"proxysql-binary-path" toml:"proxysql-binary-path" json:"proxysqlBinaryPath"`
	ProxysqlWriteTrackState                  string                       `mapstructure:"proxysql-write-track-state" toml:"proxysql-write-track-state" json:"proxysqlWriteTrackState"`
	ProxysqlreadTrackState                   string                       `mapstructure:"proxysql-read-track-state" toml:"proxysql-read-track-state" json:"proxysqlReadTrackState"`
	ProxyJanitorDebug                        bool                         `mapstructure:"proxyjanitor-debug" toml:"proxyjanitor-debug" json:"proxyjanitorDebug"`
	ProxyJanitorLogLevel                     int                          `mapstructure:"log-level-proxyjanitor" toml:"log-level-proxyjanitor" json:"proxyjanitorLogLevel"`
	ProxyJanitorHosts                        string                       `mapstructure:"proxyjanitor-servers" toml:"proxyjanitor-servers" json:"proxyjanitorServers"`
	ProxyJanitorHostsIPV6                    string                       `mapstructure:"proxyjanitor-servers-ipv6" toml:"proxyjanitor-servers-ipv6" json:"proxyjanitorServers-ipv6"`
	ProxyJanitorPort                         string                       `mapstructure:"proxyjanitor-port" toml:"proxyjanitor-port" json:"proxyjanitorPort"`
	ProxyJanitorAdminPort                    string                       `mapstructure:"proxyjanitor-admin-port" toml:"proxyjanitor-admin-port" json:"proxyjanitorAdminPort"`
	ProxyJanitorUser                         string                       `mapstructure:"proxyjanitor-user" toml:"proxyjanitor-user" json:"proxyjanitorUser"`
	ProxyJanitorPassword                     string                       `secret:"true" mapstructure:"proxyjanitor-password" toml:"proxyjanitor-password" json:"proxyjanitorPassword"`
	ProxyJanitorBinaryPath                   string                       `mapstructure:"proxyjanitor-binary-path" toml:"proxyjanitor-binary-path" json:"proxyjanitorBinaryPath"`
	MysqlRouterOn                            bool                         `mapstructure:"mysqlrouter" toml:"mysqlrouter" json:"mysqlrouter"`
	MysqlRouterDebug                         bool                         `mapstructure:"mysqlrouter-debug" toml:"mysqlrouter-debug" json:"mysqlrouterDebug"`
	MysqlRouterLogLevel                      int                          `mapstructure:"log-level-mysqlrouter" toml:"log-level-mysqlrouter" json:"mysqlrouterLogLevel"`
	MysqlRouterHosts                         string                       `mapstructure:"mysqlrouter-servers" toml:"mysqlrouter-servers" json:"mysqlrouterServers"`
	MysqlRouterJanitorWeights                string                       `mapstructure:"mysqlrouter-janitor-weights" toml:"mysqlrouter-janitor-weights" json:"mysqlrouterJanitorWeights"`
	MysqlRouterPort                          string                       `mapstructure:"mysqlrouter-port" toml:"mysqlrouter-port" json:"mysqlrouterPort"`
	MysqlRouterUser                          string                       `mapstructure:"mysqlrouter-user" toml:"mysqlrouter-user" json:"mysqlrouterUser"`
	MysqlRouterPass                          string                       `secret:"true" mapstructure:"mysqlrouter-pass" toml:"mysqlrouter-pass" json:"mysqlrouterPass"`
	MysqlRouterWritePort                     int                          `mapstructure:"mysqlrouter-write-port" toml:"mysqlrouter-write-port" json:"mysqlrouterWritePort"`
	MysqlRouterReadPort                      int                          `mapstructure:"mysqlrouter-read-port" toml:"mysqlrouter-read-port" json:"mysqlrouterReadPort"`
	MysqlRouterReadWritePort                 int                          `mapstructure:"mysqlrouter-read-write-port" toml:"mysqlrouter-read-write-port" json:"mysqlrouterReadWritePort"`
	SphinxOn                                 bool                         `mapstructure:"sphinx" toml:"sphinx" json:"sphinx"`
	SphinxDebug                              bool                         `mapstructure:"sphinx-debug" toml:"sphinx-debug" json:"sphinxDebug"`
	SphinxLogLevel                           int                          `mapstructure:"log-level-sphinx" toml:"log-level-sphinx" json:"sphinxLogLevel"`
	SphinxHosts                              string                       `mapstructure:"sphinx-servers" toml:"sphinx-servers" json:"sphinxServers"`
	SphinxHostsIPV6                          string                       `mapstructure:"sphinx-servers-ipv6" toml:"sphinx-servers-ipv6" json:"sphinxServers-ipv6"`
	SphinxJanitorWeights                     string                       `mapstructure:"sphinx-janitor-weights" toml:"sphinx-janitor-weights" json:"sphinxJanitorWeights"`
	SphinxConfig                             string                       `mapstructure:"sphinx-config" toml:"sphinx-config" json:"sphinxConfig"`
	SphinxQLPort                             string                       `mapstructure:"sphinx-sql-port" toml:"sphinx-sql-port" json:"sphinxSqlPort"`
	SphinxPort                               string                       `mapstructure:"sphinx-port" toml:"sphinx-port" json:"sphinxPort"`
	RegistryConsul                           bool                         `mapstructure:"registry-consul" toml:"registry-consul" json:"registryConsul"`
	RegistryConsulDebug                      bool                         `mapstructure:"registry-consul-debug" toml:"registry-consul-debug" json:"registryConsulDebug"`
	RegistryConsulLogLevel                   int                          `mapstructure:"log-level-registry-consul" toml:"log-level-registry-consul" json:"registryConsulLogLevel"`
	RegistryConsulCredential                 string                       `secret:"true" mapstructure:"registry-consul-credential" toml:"registry-consul-credential" json:"registryConsulCredential"`
	RegistryConsulToken                      string                       `secret:"true" mapstructure:"registry-consul-token" toml:"registry-consul-token" json:"registryConsulToken"`
	RegistryConsulHosts                      string                       `mapstructure:"registry-servers" toml:"registry-servers" json:"registryServers"`
	RegistryConsulJanitorWeights             string                       `mapstructure:"registry-janitor-weights" toml:"registry-janitor-weights" json:"registryJanitorWeights"`
	KeyPath                                  string                       `mapstructure:"keypath" toml:"-" json:"-"`
	Topology                                 string                       `mapstructure:"topology" toml:"-" json:"-"` // use by bootstrap
	TopologyTarget                           string                       `mapstructure:"topology-target" toml:"topology-target" json:"topologyTarget"`
	TopologyStaging                          bool                         `mapstructure:"topology-staging" toml:"topology-staging" json:"topologyStaging"`
	TopologyStagingRefreshScript             string                       `mapstructure:"topology-staging-refresh-script" toml:"topology-staging-refresh-script" json:"topologyStagingRefreshScript"`
	TopologyStagingPostDetachScript          string                       `mapstructure:"topology-staging-post-detach-script" toml:"topology-staging-post-detach-script" json:"topologyStagingPostDetachScript"`
	ReplicationPluginDestination             string                       `mapstructure:"replication-plugin-destination" toml:"replication-plugin-destination" json:"replicationPluginDestination"`
	ReplicationPluginTables                  string                       `mapstructure:"replication-plugin-tables" toml:"replication-plugin-tables" json:"replicationPluginTables"`
	ReplicationPluginSource                  string                       `mapstructure:"replication-plugin-source" toml:"replication-plugin-source" json:"replicationPluginSource"`
	ReplicationPluginCheckpointInterval      int                          `mapstructure:"replication-plugin-checkpoint-interval" toml:"replication-plugin-checkpoint-interval" json:"replicationPluginCheckpointInterval"`
	ReplicationPluginSubscriberTimeout       int                          `mapstructure:"replication-plugin-subscriber-timeout" toml:"replication-plugin-subscriber-timeout" json:"replicationPluginSubscriberTimeout"`
	ReplicationPluginStallTimeout            int                          `mapstructure:"replication-plugin-stall-timeout" toml:"replication-plugin-stall-timeout" json:"replicationPluginStallTimeout"`
	ReplicationPluginMergeInterval           int                          `mapstructure:"replication-plugin-merge-interval" toml:"replication-plugin-merge-interval" json:"replicationPluginMergeInterval"`
	ReplicationPluginMergeIntervalMax        int                          `mapstructure:"replication-plugin-merge-interval-max" toml:"replication-plugin-merge-interval-max" json:"replicationPluginMergeIntervalMax"`
	ReplicationPluginThreads                 int                          `mapstructure:"replication-plugin-threads" toml:"replication-plugin-threads" json:"replicationPluginThreads"`
	ReplicationPluginPackThreads             int                          `mapstructure:"replication-plugin-pack-threads" toml:"replication-plugin-pack-threads" json:"replicationPluginPackThreads"`
	ReplicationPluginRebuildThreads          int                          `mapstructure:"replication-plugin-rebuild-threads" toml:"replication-plugin-rebuild-threads" json:"replicationPluginRebuildThreads"`
	ReplicationPluginDdlTimeout              int                          `mapstructure:"replication-plugin-ddl-timeout" toml:"replication-plugin-ddl-timeout" json:"replicationPluginDdlTimeout"`
	ReplicationPluginSwitchTimeout           int                          `mapstructure:"replication-plugin-switch-timeout" toml:"replication-plugin-switch-timeout" json:"replicationPluginSwitchTimeout"`
	ReplicationPluginManticoreRtMemLimit     int                          `mapstructure:"replication-plugin-manticore-rt-mem-limit" toml:"replication-plugin-manticore-rt-mem-limit" json:"replicationPluginManticoreRtMemLimit"`
	ReplicationPluginManticorePerPartition   bool                         `mapstructure:"replication-plugin-manticore-per-partition" toml:"replication-plugin-manticore-per-partition" json:"replicationPluginManticorePerPartition"`
	ReplicationPluginRestoreBatchGB          float64                      `mapstructure:"replication-plugin-restore-batch-gb" toml:"replication-plugin-restore-batch-gb" json:"replicationPluginRestoreBatchGb"`
	ReplicationPluginSpoolMaxGB              float64                      `mapstructure:"replication-plugin-spool-max-gb" toml:"replication-plugin-spool-max-gb" json:"replicationPluginSpoolMaxGb"`
	ReplicationPluginMaxPendingMB            int                          `mapstructure:"replication-plugin-max-pending-mb" toml:"replication-plugin-max-pending-mb" json:"replicationPluginMaxPendingMb"`
	ReplicationPluginInitWriterMemoryMB      int                          `mapstructure:"replication-plugin-init-writer-memory-mb" toml:"replication-plugin-init-writer-memory-mb" json:"replicationPluginInitWriterMemoryMb"`
	ReplicationPluginSortKeyMemoryMB         int                          `mapstructure:"replication-plugin-sort-key-memory-mb" toml:"replication-plugin-sort-key-memory-mb" json:"replicationPluginSortKeyMemoryMb"`
	ReplicationPluginRocksdbCommitRows       int                          `mapstructure:"replication-plugin-rocksdb-commit-rows" toml:"replication-plugin-rocksdb-commit-rows" json:"replicationPluginRocksdbCommitRows"`
	ReplicationPluginThreadsMax              int                          `mapstructure:"replication-plugin-threads-max" toml:"replication-plugin-threads-max" json:"replicationPluginThreadsMax"`
	ReplicationPluginReloadShadow            bool                         `mapstructure:"replication-plugin-reload-shadow" toml:"replication-plugin-reload-shadow" json:"replicationPluginReloadShadow"`
	ReplicationPluginLoadPkOrder             bool                         `mapstructure:"replication-plugin-load-pk-order" toml:"replication-plugin-load-pk-order" json:"replicationPluginLoadPkOrder"`
	ReplicationPluginLoadPkRebuild           bool                         `mapstructure:"replication-plugin-load-pk-rebuild" toml:"replication-plugin-load-pk-rebuild" json:"replicationPluginLoadPkRebuild"`
	ReplicationPluginIndexPkOnly             bool                         `mapstructure:"replication-plugin-index-pk-only" toml:"replication-plugin-index-pk-only" json:"replicationPluginIndexPkOnly"`
	ReplicationPluginInitLanes               bool                         `mapstructure:"replication-plugin-init-lanes" toml:"replication-plugin-init-lanes" json:"replicationPluginInitLanes"`
	ReplicationPluginColumnstoreVersions     bool                         `mapstructure:"replication-plugin-columnstore-versions" toml:"replication-plugin-columnstore-versions" json:"replicationPluginColumnstoreVersions"`
	ReplicationPluginColumnstoreCpimport     bool                         `mapstructure:"replication-plugin-columnstore-cpimport" toml:"replication-plugin-columnstore-cpimport" json:"replicationPluginColumnstoreCpimport"`
	ReplicationPluginS3Compression           string                       `mapstructure:"replication-plugin-s3-compression" toml:"replication-plugin-s3-compression" json:"replicationPluginS3Compression"`
	ReplicationPluginIndexes                 []ReplicationPluginIndex     `mapstructure:"replication-plugin-index" toml:"replication-plugin-index" json:"replicationPluginIndexes"`
	ReplicationPluginFeedEnabled             bool                         `mapstructure:"replication-plugin-feed-enabled" toml:"replication-plugin-feed-enabled" json:"replicationPluginFeedEnabled"`
	ReplicationPluginFeedSourceCluster       string                       `mapstructure:"replication-plugin-feed-source-cluster" toml:"replication-plugin-feed-source-cluster" json:"replicationPluginFeedSourceCluster"`
	ReplicationPluginFeedDatabase            string                       `mapstructure:"replication-plugin-feed-database" toml:"replication-plugin-feed-database" json:"replicationPluginFeedDatabase"`
	ReplicationPluginFeedSchemaMap           string                       `mapstructure:"replication-plugin-feed-schema-map" toml:"replication-plugin-feed-schema-map" json:"replicationPluginFeedSchemaMap"`
	ReplicationPluginFeedTables              string                       `mapstructure:"replication-plugin-feed-tables" toml:"replication-plugin-feed-tables" json:"replicationPluginFeedTables"`
	ReplicationPluginFeedCreateSourceObjects bool                         `mapstructure:"replication-plugin-feed-create-source-objects" toml:"replication-plugin-feed-create-source-objects" json:"replicationPluginFeedCreateSourceObjects"`
	ReplicationPluginFeedRetainedMax         int                          `mapstructure:"replication-plugin-feed-retained-max" toml:"replication-plugin-feed-retained-max" json:"replicationPluginFeedRetainedMax"`
	// The S3 CDC stream between replication-manager instances (#2473): the source cluster
	// publishes its tables into a bucket prefix (replication-plugin-publish-*), the destination
	// cluster applies them (replication-plugin-feed-s3-*); an empty provider is the off switch
	ReplicationPluginPublishEnabled          bool   `mapstructure:"replication-plugin-publish-enabled" toml:"replication-plugin-publish-enabled" json:"replicationPluginPublishEnabled"`
	ReplicationPluginPublishTables           string `mapstructure:"replication-plugin-publish-tables" toml:"replication-plugin-publish-tables" json:"replicationPluginPublishTables"`
	ReplicationPluginPublishS3Provider       string `mapstructure:"replication-plugin-publish-s3-provider" toml:"replication-plugin-publish-s3-provider" json:"replicationPluginPublishS3Provider"`
	ReplicationPluginPublishS3Bucket         string `mapstructure:"replication-plugin-publish-s3-bucket" toml:"replication-plugin-publish-s3-bucket" json:"replicationPluginPublishS3Bucket"`
	ReplicationPluginPublishCloud18User      string `mapstructure:"replication-plugin-publish-cloud18-user" toml:"replication-plugin-publish-cloud18-user" json:"replicationPluginPublishCloud18User"`
	ReplicationPluginPublishCloud18Password  string `secret:"true" mapstructure:"replication-plugin-publish-cloud18-password" toml:"replication-plugin-publish-cloud18-password" json:"-"`
	ReplicationPluginPublishStartedBy        string `mapstructure:"replication-plugin-publish-started-by" toml:"replication-plugin-publish-started-by" json:"replicationPluginPublishStartedBy"`
	ReplicationPluginS3FilesS3Provider       string `mapstructure:"replication-plugin-s3files-s3-provider" toml:"replication-plugin-s3files-s3-provider" json:"replicationPluginS3filesS3Provider"`
	ReplicationPluginS3FilesBucket           string `mapstructure:"replication-plugin-s3files-bucket" toml:"replication-plugin-s3files-bucket" json:"replicationPluginS3filesBucket"`
	ReplicationPluginS3FilesPrefix           string `mapstructure:"replication-plugin-s3files-prefix" toml:"replication-plugin-s3files-prefix" json:"replicationPluginS3filesPrefix"`
	ReplicationPluginFeedS3Provider          string `mapstructure:"replication-plugin-feed-s3-provider" toml:"replication-plugin-feed-s3-provider" json:"replicationPluginFeedS3Provider"`
	ReplicationPluginFeedS3Bucket            string `mapstructure:"replication-plugin-feed-s3-bucket" toml:"replication-plugin-feed-s3-bucket" json:"replicationPluginFeedS3Bucket"`
	ReplicationPluginFeedS3SourceUri         string `mapstructure:"replication-plugin-feed-s3-source-uri" toml:"replication-plugin-feed-s3-source-uri" json:"replicationPluginFeedS3SourceUri"`
	ReplicationPluginFeedS3SourceCluster     string `mapstructure:"replication-plugin-feed-s3-source-cluster" toml:"replication-plugin-feed-s3-source-cluster" json:"replicationPluginFeedS3SourceCluster"`
	ReplicationPluginFeedS3Plugin            string `mapstructure:"replication-plugin-feed-s3-plugin" toml:"replication-plugin-feed-s3-plugin" json:"replicationPluginFeedS3Plugin"`
	ReplicationPluginFeedCloud18User         string `mapstructure:"replication-plugin-feed-cloud18-user" toml:"replication-plugin-feed-cloud18-user" json:"replicationPluginFeedCloud18User"`
	ReplicationPluginFeedCloud18Password     string `secret:"true" mapstructure:"replication-plugin-feed-cloud18-password" toml:"replication-plugin-feed-cloud18-password" json:"-"`
	ReplicationPluginFeedStartedBy           string `mapstructure:"replication-plugin-feed-started-by" toml:"replication-plugin-feed-started-by" json:"replicationPluginFeedStartedBy"`
	StagingProxyHosts                        string `mapstructure:"staging-proxy-hosts" toml:"staging-proxy-hosts" json:"stagingProxyHosts"`
	StagingServerHost                        string `mapstructure:"staging-server-host" toml:"staging-server-host" json:"stagingServerHost"`
	GraphiteMetrics                          bool   `scope:"server" mapstructure:"graphite-metrics" toml:"graphite-metrics" json:"graphiteMetrics"`
	GraphiteEmbedded                         bool   `scope:"server" mapstructure:"graphite-embedded" toml:"graphite-embedded" json:"graphiteEmbedded"`
	GraphiteWhitelist                        bool   `scope:"server" mapstructure:"graphite-whitelist" toml:"graphite-whitelist" json:"graphiteWhitelist"`
	GraphiteBlacklist                        bool   `scope:"server" mapstructure:"graphite-blacklist" toml:"graphite-blacklist" json:"graphiteBlacklist"`
	GraphiteWhitelistTemplate                string `scope:"server" mapstructure:"graphite-whitelist-template" toml:"graphite-whitelist-template" json:"graphiteWhitelistTemplate"`
	GraphiteCarbonHost                       string `scope:"server" mapstructure:"graphite-carbon-host" toml:"graphite-carbon-host" json:"graphiteCarbonHost"`
	GraphiteCarbonPort                       int    `scope:"server" mapstructure:"graphite-carbon-port" toml:"graphite-carbon-port" json:"graphiteCarbonPort"`
	GraphiteCarbonApiPort                    int    `scope:"server" mapstructure:"graphite-carbon-api-port" toml:"graphite-carbon-api-port" json:"graphiteCarbonApiPort"`
	GraphiteCarbonServerPort                 int    `scope:"server" mapstructure:"graphite-carbon-server-port" toml:"graphite-carbon-server-port" json:"graphiteCarbonServerPort"`
	GraphiteCarbonLinkPort                   int    `scope:"server" mapstructure:"graphite-carbon-link-port" toml:"graphite-carbon-link-port" json:"graphiteCarbonLinkPort"`
	GraphiteCarbonPicklePort                 int    `scope:"server" mapstructure:"graphite-carbon-pickle-port" toml:"graphite-carbon-pickle-port" json:"graphiteCarbonPicklePort"`
	GraphiteCarbonPprofPort                  int    `scope:"server" mapstructure:"graphite-carbon-pprof-port" toml:"graphite-carbon-pprof-port" json:"graphiteCarbonPprofPort"`
	GraphiteMetricsQueueLimit                int    `mapstructure:"graphite-metrics-queue-limit" toml:"graphite-metrics-queue-limit" json:"graphiteMetricsQueueLimit"`
	SysbenchBinaryPath                       string `scope:"server" mapstructure:"sysbench-binary-path" toml:"sysbench-binary-path" json:"sysbenchBinaryPath"`
	SysbenchTest                             string `mapstructure:"sysbench-test" toml:"sysbench-test" json:"sysbenchBinaryTest"`
	SysbenchV1                               bool   `scope:"server" mapstructure:"sysbench-v1" toml:"sysbench-v1" json:"sysbenchV1"` // deprecated, version is now detected by binary
	SysbenchTime                             int    `mapstructure:"sysbench-time" toml:"sysbench-time" json:"sysbenchTime"`
	SysbenchThreads                          int    `mapstructure:"sysbench-threads" toml:"sysbench-threads" json:"sysbenchThreads"`
	SysbenchTables                           int    `mapstructure:"sysbench-tables" toml:"sysbench-tables" json:"sysbenchTables"`
	SysbenchScale                            int    `mapstructure:"sysbench-scale" toml:"sysbench-scale" json:"sysbenchScale"`
	SysbenchForcePK                          bool   `mapstructure:"sysbench-force-pk" toml:"sysbench-force-pk" json:"sysbenchForcePk"`
	Arbitration                              bool   `scope:"server" mapstructure:"arbitration-external" toml:"arbitration-external" json:"arbitrationExternal"`
	ArbitrationSasSecret                     string `secret:"true" scope:"server" mapstructure:"arbitration-external-secret" toml:"arbitration-external-secret" json:"arbitrationExternalSecret"`
	ArbitrationSasHosts                      string `scope:"server" mapstructure:"arbitration-external-hosts" toml:"arbitration-external-hosts" json:"arbitrationExternalHosts"`
	ArbitrationSasUniqueId                   int    `scope:"server" mapstructure:"arbitration-external-unique-id" toml:"arbitration-external-unique-id" json:"arbitrationExternalUniqueId"`
	ArbitrationPeerHosts                     string `scope:"server" mapstructure:"arbitration-peer-hosts" toml:"arbitration-peer-hosts" json:"arbitrationPeerHosts"`
	ArbitrationFailedMasterScript            string `scope:"server" mapstructure:"arbitration-failed-master-script" toml:"arbitration-failed-master-script" json:"arbitrationFailedMasterScript"`
	ArbitratorAddress                        string `mapstructure:"arbitrator-bind-address" toml:"arbitrator-bind-address" json:"arbitratorBindAddress"`
	ArbitratorDriver                         string `mapstructure:"arbitrator-driver" toml:"arbitrator-driver" json:"arbitratorDriver"`
	ArbitratorURICheck                       bool   `mapstructure:"arbitrator-uri-check" toml:"arbitrator-uri-check" json:"arbitratorUriCheck"`
	ArbitratorURICheckURL                    string `mapstructure:"arbitrator-uri-check-url" toml:"arbitrator-uri-check-url" json:"arbitratorUriCheckUrl"`
	ArbitratorConnectTimeout                 int    `mapstructure:"arbitrator-connect-timeout" toml:"arbitrator-connect-timeout" json:"arbitratorConnectTimeout"`
	ArbitrationReadTimout                    int    `scope:"server" mapstructure:"arbitration-read-timeout" toml:"arbitration-read-timeout" json:"arbitrationReadTimout"`
	ArbitrationVerdictStreak                 int    `mapstructure:"arbitration-verdict-streak" toml:"arbitration-verdict-streak" json:"arbitrationVerdictStreak"`
	SwitchoverCopyOldLeaderGtid              bool   `toml:"-" json:"-"` //suspicious code
	Test                                     bool   `mapstructure:"test" toml:"test" json:"test"`
	TestInjectTraffic                        bool   `mapstructure:"test-inject-traffic" toml:"test-inject-traffic" json:"testInjectTraffic"`
	TestInjectTrafficStaging                 bool   `mapstructure:"test-inject-traffic-staging" toml:"test-inject-traffic-staging" json:"testInjectTrafficStaging"`
	InjectTrafficMode                        string `mapstructure:"inject-traffic-mode" toml:"inject-traffic-mode" json:"injectTrafficMode"`
	Enterprise                               bool   `toml:"enterprise" json:"enterprise"` //used to talk to opensvc collector
	KubeConfig                               string `mapstructure:"kube-config" toml:"kube-config" json:"kubeConfig"`
	SlapOSConfig                             string `mapstructure:"slapos-config" toml:"slapos-config" json:"slaposConfig"`
	SlapOSDBPartitions                       string `mapstructure:"slapos-db-partitions" toml:"slapos-db-partitions" json:"slaposDbPartitions"`
	SlapOSProxySQLPartitions                 string `mapstructure:"slapos-proxysql-partitions" toml:"slapos-proxysql-partitions" json:"slaposProxysqlPartitions"`
	SlapOSHaProxyPartitions                  string `mapstructure:"slapos-haproxy-partitions" toml:"slapos-haproxy-partitions" json:"slaposHaproxyPartitions"`
	SlapOSMaxscalePartitions                 string `mapstructure:"slapos-maxscale-partitions" toml:"slapos-maxscale-partitions" json:"slaposMaxscalePartitions"`
	SlapOSShardProxyPartitions               string `mapstructure:"slapos-shardproxy-partitions" toml:"slapos-shardproxy-partitions" json:"slaposShardproxyPartitions"`
	SlapOSSphinxPartitions                   string `mapstructure:"slapos-sphinx-partitions" toml:"slapos-sphinx-partitions" json:"slaposSphinxPartitions"`
	SlapOSAppPartitions                      string `mapstructure:"slapos-app-partitions" toml:"slapos-app-partitions" json:"slaposAppPartitions"`
	ProvHost                                 string `mapstructure:"opensvc-host" toml:"opensvc-host" json:"opensvcHost"`
	OnPremiseSSH                             bool   `mapstructure:"onpremise-ssh" toml:"onpremise-ssh" json:"onpremiseSsh"`
	OnPremiseSSHPort                         int    `mapstructure:"onpremise-ssh-port" toml:"onpremise-ssh-port" json:"onpremiseSshPort"`
	OnPremiseSSHCredential                   string `secret:"true" mapstructure:"onpremise-ssh-credential" toml:"onpremise-ssh-credential" json:"onpremiseSshCredential"`
	OnPremiseSSHPrivateKey                   string `mapstructure:"onpremise-ssh-private-key" toml:"onpremise-ssh-private-key" json:"onpremiseSshPrivateKey"`
	OnPremiseSSHStartDbScript                string `mapstructure:"onpremise-ssh-start-db-script" toml:"onpremise-ssh-start-db-script" json:"onpremiseSshStartDbScript"`
	OnPremiseSSHStartProxyScript             string `mapstructure:"onpremise-ssh-start-proxy-script" toml:"onpremise-ssh-start-proxy-script" json:"onpremiseSshStartProxyScript"`
	OnPremiseSSHStopProxyScript              string `mapstructure:"onpremise-ssh-stop-proxy-script" toml:"onpremise-ssh-stop-proxy-script" json:"onpremiseSshStopProxyScript"`
	OnPremiseSSHDbJobScript                  string `mapstructure:"onpremise-ssh-db-job-script" toml:"onpremise-ssh-db-job-script" json:"onpremiseSshDbJobScript"`
	OnPremiseSSHUpgradeDbScript              string `mapstructure:"onpremise-ssh-upgrade-db-script" toml:"onpremise-ssh-upgrade-db-script" json:"onpremiseSshUpgradeDbScript"`
	ProxmoxAPIURL                            string `mapstructure:"proxmox-api-url" toml:"proxmox-api-url" json:"proxmoxApiUrl"`
	ProxmoxAPIToken                          string `secret:"true" mapstructure:"proxmox-api-token" toml:"proxmox-api-token" json:"proxmoxApiToken"`
	ProxmoxAPIInsecure                       bool   `mapstructure:"proxmox-api-insecure" toml:"proxmox-api-insecure" json:"proxmoxApiInsecure"`
	ProvDbHostVmids                          string `mapstructure:"prov-db-host-vmids" toml:"prov-db-host-vmids" json:"provDbHostVmids"`
	ProvDbHostTemplate                       string `mapstructure:"prov-db-host-template" toml:"prov-db-host-template" json:"provDbHostTemplate"`
	ProvProxyHostTemplate                    string `mapstructure:"prov-proxy-host-template" toml:"prov-proxy-host-template" json:"provProxyHostTemplate"`
	ProvDbHostImageURL                       string `mapstructure:"prov-db-host-image-url" toml:"prov-db-host-image-url" json:"provDbHostImageUrl"`
	ProvDbHostImageChecksum                  string `mapstructure:"prov-db-host-image-checksum" toml:"prov-db-host-image-checksum" json:"provDbHostImageChecksum"`
	ProvDbRollingUpgradeHost                 bool   `mapstructure:"prov-db-rolling-upgrade-host" toml:"prov-db-rolling-upgrade-host" json:"provDbRollingUpgradeHost"`
	ProvDbHostUpgradeScript                  string `mapstructure:"prov-db-host-upgrade-script" toml:"prov-db-host-upgrade-script" json:"provDbHostUpgradeScript"`
	ProvDbHostRebootTimeout                  int    `mapstructure:"prov-db-host-reboot-timeout" toml:"prov-db-host-reboot-timeout" json:"provDbHostRebootTimeout"`
	ProvOpensvcP12Certificate                string `mapstructure:"opensvc-p12-certificate" toml:"opensvc-p12-certificate" json:"opensvcP12Certificate"`
	ProvOpensvcP12Secret                     string `secret:"true" mapstructure:"opensvc-p12-secret" toml:"opensvc-p12-secret" json:"opensvcP12Secret"`
	ProvOpensvcUseCollectorAPI               bool   `mapstructure:"opensvc-use-collector-api" toml:"opensvc-use-collector-api" json:"opensvcUseCollectorApi"`
	ProvOpensvcCollectorAccount              string `mapstructure:"opensvc-collector-account" toml:"opensvc-collector-account" json:"opensvcCollectorAccount"`
	ProvOpensvcV3ProvisionDelay              int    `mapstructure:"opensvc-v3-provision-delay" toml:"opensvc-v3-provision-delay" json:"opensvcV3ProvisionDelay"`
	ProvOpensvcImageForcePull                bool   `mapstructure:"opensvc-image-force-pull" toml:"opensvc-image-force-pull" json:"opensvcImageForcePull"`
	ProvOpensvcUseOrchestratedStart          bool   `mapstructure:"opensvc-use-orchestrated-start" toml:"opensvc-use-orchestrated-start" json:"opensvcUseOrchestratedStart"`
	ProvUser                                 string `mapstructure:"opensvc-user" toml:"opensvc-user" json:"opensvcUser"`
	ProvCodeApp                              string `mapstructure:"opensvc-codeapp" toml:"opensvc-codeapp" json:"opensvcCodeapp"`
	ProvEventTimeout                         int    `mapstructure:"prov-timeout" toml:"prov-timeout" json:"provEventTimeout"`
	ProvSerialized                           bool   `mapstructure:"prov-serialized" toml:"prov-serialized" json:"provSerialized"`
	ProvObjectAllowOverwrite                 bool   `mapstructure:"prov-object-allow-overwrite" toml:"prov-object-allow-overwrite" json:"provObjectAllowOverwrite"`
	ProvOrchestrator                         string `mapstructure:"prov-orchestrator" toml:"prov-orchestrator" json:"provOrchestrator"`
	ProvOrchestratorEnable                   string `mapstructure:"prov-orchestrator-enable" toml:"prov-orchestrator-enable" json:"provOrchestratorEnable"`
	ProvOrchestratorCluster                  string `mapstructure:"prov-orchestrator-cluster" toml:"prov-orchestrator-cluster" json:"provOrchestratorCluster"`
	// ProvOrchestratorName is the [orchestrator.<name>] block prov-orchestrator names, empty for
	// the flat form; ProvOrchestrator then holds the block's type (orchestrator_block.go)
	ProvOrchestratorName string `mapstructure:"-" toml:"-" json:"provOrchestratorName"`
	// Orchestrators are the named blocks (server level, OrchestratorBlocks / SetOrchestratorBlocks)
	Orchestrators map[string]*OrchestratorConfig `mapstructure:"-" toml:"-" json:"-"`
	// orchestratorKeys and orchestratorSecrets are the keys, and the secrets, the block in use sets
	orchestratorKeys    []string
	orchestratorSecrets map[string]string
	// orchestratorDefaultKeys and orchestratorDefaultSecrets are the cluster's own keys (the SSH
	// identity) a block written before still holds: its value stands in for a cluster without one
	orchestratorDefaultKeys    []string
	orchestratorDefaultSecrets map[string]string
	// instanceOrchestratorType and instanceOrchestratorValues: the type the instance's own
	// settings describe, and the instance's values of its type-scoped keys this cluster does not
	// set itself (IsOrchestratorInstanceKey, #2681). A cluster of that type inherits them, one of
	// another type does not (ScopeInstanceOrchestratorKeys).
	instanceOrchestratorType   string
	instanceOrchestratorValues map[string]InstanceOrchestratorValue
	// the script contract (ORCHESTRATOR_INTERFACE.md section 4.1)
	ProvOrchestratorScript        string `mapstructure:"prov-orchestrator-script" toml:"prov-orchestrator-script" json:"provOrchestratorScript"`
	ProvOrchestratorScriptTimeout int    `mapstructure:"prov-orchestrator-script-timeout" toml:"prov-orchestrator-script-timeout" json:"provOrchestratorScriptTimeout"`
	ProvOrchestratorScriptEnv     string `mapstructure:"prov-orchestrator-script-env" toml:"prov-orchestrator-script-env" json:"provOrchestratorScriptEnv"`
	ProvDbUpgradeMajorReprov                 bool   `mapstructure:"prov-db-upgrade-major-reprov" toml:"prov-db-upgrade-major-reprov" json:"provDbUpgradeMajorReprov"`
	ProvOrchestratorDeploymentUpgradeOnStart bool   `mapstructure:"prov-orchestrator-deployment-upgrade-on-start" toml:"prov-orchestrator-deployment-upgrade-on-start" json:"provOrchestratorDeploymentUpgradeOnStart"`
	ProvDBApplyDynamicConfig                 bool   `mapstructure:"prov-db-apply-dynamic-config" toml:"prov-db-apply-dynamic-config" json:"provDBApplyDynamicConfig"`
	ProvDBDynamicResource                    bool   `mapstructure:"prov-db-dynamic-resource" toml:"prov-db-dynamic-resource" json:"provDbDynamicResource"`
	ProvAppDynamicResource                   bool   `mapstructure:"prov-app-dynamic-resource" toml:"prov-app-dynamic-resource" json:"provAppDynamicResource"`                       // apps follow a memory/cores (APU) change live: cgroup, configurator, reload (app_resize_dynamic.go)
	AppConfigInSection                       bool   `mapstructure:"app-config-in-section" toml:"app-config-in-section" json:"appConfigInSection"`                                   // the apps are saved as [[saved-<cluster>.apps]] in the cluster's config (APP_CONFIG_SECTION.md); off: one apps/<app>.toml per app, as before
	ProvDBResourceAlign                      string `mapstructure:"prov-db-resource-align" toml:"prov-db-resource-align" json:"provDbResourceAlign"`                                // container memory cap alignment to the DBU tier: "plan" (default) / "up" / "off"
	ProvDBDynamicResizePolicy                string `mapstructure:"prov-db-dynamic-resize-policy" toml:"prov-db-dynamic-resize-policy" json:"provDBDynamicResizePolicy"`            // WHEN a live memory resize applies: "scale-speed" (default) / "daily-time"
	ProvDBDynamicResizeDailyTime             string `mapstructure:"prov-db-dynamic-resize-daily-time" toml:"prov-db-dynamic-resize-daily-time" json:"provDBDynamicResizeDailyTime"` // HH:MM daily window when policy = daily-time
	ProvDBOvercommitPct                      int    `mapstructure:"prov-db-overcommit-pct" toml:"prov-db-overcommit-pct" json:"provDbOvercommitPct"`                                // COMMERCIAL scalability-up barrier: max % the dynamic resource change may auto-grow the plan (plan × (1+pct/100)) before a plan raise is required. Not a technical cap formula (see ResourceManager.CanGrowBeyondPlan)
	ProvDBUndercommitPct                     int    `mapstructure:"prov-db-undercommit-pct" toml:"prov-db-undercommit-pct" json:"provDbUndercommitPct"`                             // scale-down floor: auto-shrink never under floor(plan x (1 - pct/100)) DBU/node, min 1 -- the pendant of prov-db-overcommit-pct
	ProvDBCapSafetyPct                       int    `mapstructure:"prov-db-cap-safety-pct" toml:"prov-db-cap-safety-pct" json:"provDbCapSafetyPct"`                                 // HIGH-water margin: a server is "over" a reference on an axis when consumed >= ref x (1 - pct/100). Drives raise-resources (vs config) and cap-up (vs plan). Default 15 (85%)
	ProvDBCapShrinkPct                       int    `mapstructure:"prov-db-cap-shrink-pct" toml:"prov-db-cap-shrink-pct" json:"provDbCapShrinkPct"`                                 // LOW-water margin: a server is "under" a reference on an axis when consumed <= ref x (pct/100). Drives shrink-resources (vs config) and cap-down (vs plan). The dead-band [shrink-pct, 100-safety-pct] = status quo (anti-flap). Default 50
	// Client-settable SCALE SPEED: how long a saturation must persist before repman scales the
	// resources up. Today this behaviour was fixed at 1 minute; this makes it a client knob.
	// A duration string; the default 1m is the current (fastest) behaviour. The down/plan
	// variants (ScaleDownConfigInPlan, ScaleUp/DownPlan) will follow the same naming when wired.
	ScaleUpConfigInPlanSpeed             string `mapstructure:"prov-db-scale-up-config-in-plan-speed" toml:"prov-db-scale-up-config-in-plan-speed" json:"scaleUpConfigInPlanSpeed"`       // sustain duration before scaling UP a server's config resources within the plan. Default 1m
	ScaleDownConfigInPlanSpeed           string `mapstructure:"prov-db-scale-down-config-in-plan-speed" toml:"prov-db-scale-down-config-in-plan-speed" json:"scaleDownConfigInPlanSpeed"` // sustain duration before scaling DOWN a server's config resources within the plan. Default 5m
	ScaleUpPlanSpeed                     string `mapstructure:"prov-db-scale-up-plan-speed" toml:"prov-db-scale-up-plan-speed" json:"scaleUpPlanSpeed"`                                   // sustain duration before raising the PLAN (cap up) -- commercial, slower than in-plan. Default 30m
	ScaleDownPlanSpeed                   string `mapstructure:"prov-db-scale-down-plan-speed" toml:"prov-db-scale-down-plan-speed" json:"scaleDownPlanSpeed"`                             // sustain duration before lowering the PLAN (cap down) -- most conservative, don't yo-yo the billed plan. Default 1h
	ProvDBDynamicResourceCanChangeScript string `mapstructure:"prov-db-dynamic-resource-can-change-script" toml:"prov-db-dynamic-resource-can-change-script" json:"provDbDynamicResourceCanChangeScript"`
	ProvDBDynamicResourceChangeScript    string `mapstructure:"prov-db-dynamic-resource-change-script" toml:"prov-db-dynamic-resource-change-script" json:"provDbDynamicResourceChangeScript"`
	ProvPlanIncreaseScript               string `mapstructure:"prov-plan-increase-script" toml:"prov-plan-increase-script" json:"provPlanIncreaseScript"`
	ProvDBResourceRaisedOverPlanScript   string `mapstructure:"prov-db-resource-raised-over-plan-script" toml:"prov-db-resource-raised-over-plan-script" json:"provDbResourceRaisedOverPlanScript"`
	ProvDBConfig                         bool   `mapstructure:"prov-db-config" toml:"prov-db-config" json:"provDbConfig"`
	ProvDBForceWriteConfig               bool   `mapstructure:"prov-db-force-write-config" toml:"prov-db-force-write-config" json:"provDBForceWriteConfig"`
	ProvDBConfigPreserve                 bool   `mapstructure:"prov-db-config-preserve" toml:"prov-db-config-preserve" json:"provDbConfigPreserve"`
	ProvDBConfigSingleFile               bool   `mapstructure:"prov-db-config-single-file" toml:"prov-db-config-single-file" json:"provDbConfigSingleFile"` // #1495: conf.d holds one replication-manager.cnf, the tags merged, the server's unknown options left out; off: one fragment per tag
	ProvDBConfigSeriesFilter             bool   `mapstructure:"prov-db-config-series-filter" toml:"prov-db-config-series-filter" json:"provDbConfigSeriesFilter"` // #2696: the options the server's release series does not know are left out of its rendered configuration; off: rendered unfiltered
	ProvDBConfigPreserveVars             string `mapstructure:"prov-db-config-preserve-vars" toml:"prov-db-config-preserve-vars" json:"provDbConfigPreserveVars"`
	ProvDBHttpProxy                      string `mapstructure:"prov-db-http-proxy" toml:"prov-db-http-proxy" json:"provDbHttpProxy"`    // HTTP(S) proxy of the database containers (an IPv6-only infrastructure's declared proxy): a URL, or node=URL pairs; empty: none
	ProvDBNoProxy                        string `mapstructure:"prov-db-no-proxy" toml:"prov-db-no-proxy" json:"provDbNoProxy"`          // names and ranges the database containers reach without the proxy, added to localhost and the cluster's own names
	ProvDbS3Provider                     string `mapstructure:"prov-db-s3-provider" toml:"prov-db-s3-provider" json:"provDbS3Provider"` // S3 provider of the cluster (its S3 providers) that backs the MariaDB S3 storage engine of the database nodes; empty: no backend
	ProvDBClientBasedir                  string `mapstructure:"prov-db-client-basedir" toml:"prov-db-client-basedir" json:"provDbClientBasedir"`
	ProvDBBinaryBasedir                  string `mapstructure:"prov-db-binary-basedir" toml:"prov-db-binary-basedir" json:"provDbBinaryBasedir"`
	ProvDBBinaryLogName                  string `mapstructure:"prov-db-binary-log-name" toml:"prov-db-binary-log-name" json:"provDbBinaryLogName"`
	ProvType                             string `mapstructure:"prov-db-service-type" toml:"prov-db-service-type" json:"provDbServiceType"`
	ProvAgents                           string `mapstructure:"prov-db-agents" toml:"prov-db-agents" json:"provDbAgents"`
	ProvMem                              string `measurement:"M,bytes,required" mapstructure:"prov-db-memory" toml:"prov-db-memory" json:"provDbMemory"`
	ProvMemSharedPct                     string `mapstructure:"prov-db-memory-shared-pct" toml:"prov-db-memory-shared-pct" json:"provDbMemorySharedPct"`
	ProvMemThreadedPct                   string `mapstructure:"prov-db-memory-threaded-pct" toml:"prov-db-memory-threaded-pct" json:"provDbMemoryThreadedPct"`
	ProvIops                             string `mapstructure:"prov-db-disk-iops" toml:"prov-db-disk-iops" json:"provDbDiskIops"`
	ProvIopsLatency                      string `mapstructure:"prov-db-disk-iops-latency" toml:"prov-db-disk-iops-latency" json:"provDbDiskIopsLatency"`
	ProvExpireLogDays                    int    `mapstructure:"prov-db-expire-log-days" toml:"prov-db-expire-log-days" json:"provDbExpireLogDays"`
	ProvBinlogTotalSizePct               int    `mapstructure:"prov-db-binlog-total-size-pct" toml:"prov-db-binlog-total-size-pct" json:"provDbBinlogTotalSizePct"`                                           // max_binlog_total_size as a % of prov-db-disk-size (template env SVC_CONF_ENV_MAX_BINLOG_TOTAL_SIZE, 2G floor, #2124)
	ProvReplicationParallelThreads       int    `mapstructure:"prov-db-replication-parallel-threads" toml:"prov-db-replication-parallel-threads" json:"provDbReplicationParallelThreads"`                     // slave_parallel_threads written by the configurator (template env SVC_CONF_ENV_SLAVE_PARALLEL_THREADS); concurrency to absorb latency, NOT tied to cores
	ProvReplicationDomainParallelThreads int    `mapstructure:"prov-db-replication-domain-parallel-threads" toml:"prov-db-replication-domain-parallel-threads" json:"provDbReplicationDomainParallelThreads"` // slave_domain_parallel_threads (SVC_CONF_ENV_SLAVE_DOMAIN_PARALLEL_THREADS); 0 = no per-domain cap (MariaDB default)
	ProvMaxConnections                   int    `mapstructure:"prov-db-max-connections" toml:"prov-db-max-connections" json:"provDbMaxConnections"`
	ProvCores                            string `mapstructure:"prov-db-cpu-cores" toml:"prov-db-cpu-cores" json:"provDbCpuCores"`
	ProvTags                             string `mapstructure:"prov-db-tags" toml:"prov-db-tags" json:"provDbTags"`
	ProvBinaryInTarball                  bool   `mapstructure:"prov-db-binary-in-tarball" toml:"prov-db-binary-in-tarball" json:"provDbBinaryInTarball"`
	ProvBinaryTarballName                string `mapstructure:"prov-db-binary-tarball-name" toml:"prov-db-binary-tarball-name" json:"provDbBinaryTarballName"`
	ProvDomain                           string `mapstructure:"prov-db-domain" toml:"prov-db-domain" json:"provDbDomain"`
	ProvDisk                             string `measurement:"G,bytes,required" mapstructure:"prov-db-disk-size" toml:"prov-db-disk-size" json:"provDbDiskSize"`
	ProvDiskSystemSize                   string `measurement:"G,bytes,required" mapstructure:"prov-db-disk-system-size" toml:"prov-db-disk-system-size" json:"provDbDiskSystemSize"`
	ProvDiskTempSize                     string `measurement:"M,bytes,required" mapstructure:"prov-db-disk-temp-size" toml:"prov-db-disk-temp-size" json:"provDbDiskTempSize"`
	ProvDiskDockerSize                   string `measurement:"G,bytes,required" mapstructure:"prov-db-disk-docker-size" toml:"prov-db-disk-docker-size" json:"provDbDiskDockerSize"`
	ProvVolumeDocker                     string `mapstructure:"prov-db-volume-docker" toml:"prov-db-volume-docker" json:"provDbVolumeDocker"`
	ProvVolumeData                       string `mapstructure:"prov-db-volume-data" toml:"prov-db-volume-data" json:"provDbVolumeData"`
	ProvVolumeDataFailover               string `mapstructure:"prov-db-volume-data-failover" toml:"prov-db-volume-data-failover" json:"provDbVolumeDataFailover"` // active-passive: the failover-capable pool of the single server's data volume (#2004)
	ProvDBRunAsUID                       string `mapstructure:"prov-db-run-as-uid" toml:"prov-db-run-as-uid" json:"provDbRunAsUid"`
	ProvDBVolumeUID                      string `mapstructure:"prov-db-volume-uid" toml:"prov-db-volume-uid" json:"provDbVolumeUid"`
	ProvDiskFS                           string `mapstructure:"prov-db-disk-fs" toml:"prov-db-disk-fs" json:"provDbDiskFs"`
	ProvDiskFSCompress                   string `mapstructure:"prov-db-disk-fs-compress" toml:"prov-db-disk-fs-compress" json:"provDbDiskFsCompress"`
	ProvDiskPool                         string `mapstructure:"prov-db-disk-pool" toml:"prov-db-disk-pool" json:"provDbDiskPool"`
	ProvDiskDevice                       string `mapstructure:"prov-db-disk-device" toml:"prov-db-disk-device" json:"provDbDiskDevice"`
	ProvDiskType                         string `mapstructure:"prov-db-disk-type" toml:"prov-db-disk-type" json:"provDbDiskType"`
	ProvDiskSnapshot                     bool   `mapstructure:"prov-db-disk-snapshot-prefered-master" toml:"prov-db-disk-snapshot-prefered-master" json:"provDbDiskSnapshotPreferedMaster"`
	ProvDiskSnapshotKeep                 int    `mapstructure:"prov-db-disk-snapshot-keep" toml:"prov-db-disk-snapshot-keep" json:"provDbDiskSnapshotKeep"`
	ProvNetIface                         string `mapstructure:"prov-db-net-iface" toml:"prov-db-net-iface" json:"provDbNetIface"`
	ProvNetmask                          string `mapstructure:"prov-db-net-mask" toml:"prov-db-net-mask" json:"provDbNetMask"`
	ProvGateway                          string `mapstructure:"prov-db-net-gateway" toml:"prov-db-net-gateway" json:"provDbNetGateway"`
	ProvUseIpv6                          bool   `mapstructure:"prov-use-ipv6" toml:"prov-use-ipv6" json:"provUseIpv6"`
	ProvDbImg                            string `mapstructure:"prov-db-docker-img" toml:"prov-db-docker-img" json:"provDbDockerImg"`
	ProvDbImgResolved                    string `mapstructure:"prov-db-docker-img-resolved" toml:"prov-db-docker-img-resolved" json:"provDbDockerImgResolved"`
	ProvDbDockerXtrabackupImg            string `mapstructure:"prov-db-docker-xtrabackup-img" toml:"prov-db-docker-xtrabackup-img" json:"provDbDockerXtrabackupImg"`
	ProvDbDockerEnginesBundle            bool   `mapstructure:"prov-db-docker-engines-bundle" toml:"prov-db-docker-engines-bundle" json:"provDbDockerEnginesBundle"`
	ProvDbColumnstoreThreads             bool   `mapstructure:"prov-db-columnstore-threads" toml:"prov-db-columnstore-threads" json:"provDbColumnstoreThreads"`
	ProvDbColumnstoreDiskAggregation     bool   `mapstructure:"prov-db-columnstore-disk-aggregation" toml:"prov-db-columnstore-disk-aggregation" json:"provDbColumnstoreDiskAggregation"`
	ProvDbColumnstoreDiskJoin            bool   `mapstructure:"prov-db-columnstore-disk-join" toml:"prov-db-columnstore-disk-join" json:"provDbColumnstoreDiskJoin"`
	ProvDbColumnstoreBlockCacheMb        int    `mapstructure:"prov-db-columnstore-block-cache-mb" toml:"prov-db-columnstore-block-cache-mb" json:"provDbColumnstoreBlockCacheMb"`
	ProvDbColumnstoreUmMemMb             int    `mapstructure:"prov-db-columnstore-um-mem-mb" toml:"prov-db-columnstore-um-mem-mb" json:"provDbColumnstoreUmMemMb"`
	ProvDBDockerTmpfsSize                string `measurement:"M,bytes" mapstructure:"prov-db-docker-tmpfs-size" toml:"prov-db-docker-tmpfs-size" json:"provDbDockerTmpfsSize"`
	ProvDBDockerRunArgs                  string `mapstructure:"prov-db-docker-run-args" toml:"prov-db-docker-run-args" json:"provDbDockerRunArgs"`
	ProvDBDockerRunArgsLimit             bool   `mapstructure:"prov-db-docker-run-args-limit" toml:"prov-db-docker-run-args-limit" json:"provDbDockerRunArgsLimit"`
	ProvDBDockerJemallocPreload          string `mapstructure:"prov-db-docker-jemalloc-preload" toml:"prov-db-docker-jemalloc-preload" json:"provDbDockerJemallocPreload"`
	ProvDBJobsDockerRunArgs              string `mapstructure:"prov-db-jobs-docker-run-args" toml:"prov-db-jobs-docker-run-args" json:"provDbJobsDockerRunArgs"`
	ProvDatadirVersion                   string `mapstructure:"prov-db-datadir-version" toml:"prov-db-datadir-version" json:"provDbDatadirVersion"`
	ProvDBLoadSQL                        string `mapstructure:"prov-db-load-sql" toml:"prov-db-load-sql" json:"provDbLoadSql"`
	ProvDBLoadCSV                        string `mapstructure:"prov-db-load-csv" toml:"prov-db-load-csv" json:"provDbLoadCsv"`
	ProvProxType                         string `mapstructure:"prov-proxy-service-type" toml:"prov-proxy-service-type" json:"provProxyServiceType"`
	ProvProxAgents                       string `mapstructure:"prov-proxy-agents" toml:"prov-proxy-agents" json:"provProxyAgents"`
	ProvProxAgentsFailover               string `mapstructure:"prov-proxy-agents-failover" toml:"prov-proxy-agents-failover" json:"provProxyAgentsFailover"`
	ProvProxMem                          string `measurement:"M,bytes,required" mapstructure:"prov-proxy-memory" toml:"prov-proxy-memory" json:"provProxyMemory"`
	ProvProxCores                        string `mapstructure:"prov-proxy-cpu-cores" toml:"prov-proxy-cpu-cores" json:"provProxyCpuCores"`
	ProvProxDisk                         string `measurement:"G,bytes,required" mapstructure:"prov-proxy-disk-size" toml:"prov-proxy-disk-size" json:"provProxyDiskSize"`
	ProvProxyApu                         int    `mapstructure:"prov-proxy-apu" toml:"prov-proxy-apu" json:"provProxyApu"`
	ProvProxDiskFS                       string `mapstructure:"prov-proxy-disk-fs" toml:"prov-proxy-disk-fs" json:"provProxyDiskFs"`
	ProvProxDiskPool                     string `mapstructure:"prov-proxy-disk-pool" toml:"prov-proxy-disk-pool" json:"provProxyDiskPool"`
	ProvProxDiskDevice                   string `mapstructure:"prov-proxy-disk-device" toml:"prov-proxy-disk-device" json:"provProxyDiskDevice"`
	ProvProxDiskType                     string `mapstructure:"prov-proxy-disk-type" toml:"prov-proxy-disk-type" json:"provProxyDiskType"`
	ProvProxVolumeData                   string `mapstructure:"prov-proxy-volume-data" toml:"prov-proxy-volume-data" json:"provProxyVolumeData"`
	ProvProxNetIface                     string `mapstructure:"prov-proxy-net-iface" toml:"prov-proxy-net-iface" json:"provProxyNetIface"`
	ProvProxNetmask                      string `mapstructure:"prov-proxy-net-mask" toml:"prov-proxy-net-mask" json:"provProxyNetMask"`
	ProvProxGateway                      string `mapstructure:"prov-proxy-net-gateway" toml:"prov-proxy-net-gateway" json:"provProxyNetGateway"`
	ProvProxRouteAddr                    string `mapstructure:"prov-proxy-route-addr" toml:"prov-proxy-route-addr" json:"provProxyRouteAddr"`
	ProvProxRoutePort                    string `mapstructure:"prov-proxy-route-port" toml:"prov-proxy-route-port" json:"provProxyRoutePort"`
	ProvProxRouteMask                    string `mapstructure:"prov-proxy-route-mask" toml:"prov-proxy-route-mask" json:"provProxyRouteMask"`
	ProvProxRoutePolicy                  string `mapstructure:"prov-proxy-route-policy" toml:"prov-proxy-route-policy" json:"provProxyRoutePolicy"`
	ProvProxShardingImg                  string `mapstructure:"prov-proxy-docker-shardproxy-img" toml:"prov-proxy-docker-shardproxy-img" json:"provProxyDockerShardproxyImg"`
	ProvProxMaxscaleImg                  string `mapstructure:"prov-proxy-docker-maxscale-img" toml:"prov-proxy-docker-maxscale-img" json:"provProxyDockerMaxscaleImg"`
	ProvProxHaproxyImg                   string `mapstructure:"prov-proxy-docker-haproxy-img" toml:"prov-proxy-docker-haproxy-img" json:"provProxyDockerHaproxyImg"`
	ProvProxProxysqlImg                  string `mapstructure:"prov-proxy-docker-proxysql-img" toml:"prov-proxy-docker-proxysql-img" json:"provProxyDockerProxysqlImg"`
	ProvProxMysqlRouterImg               string `mapstructure:"prov-proxy-docker-mysqlrouter-img" toml:"prov-proxy-docker-mysqlrouter-img" json:"provProxyDockerMysqlrouterImg"`
	ProvProxDockerRunArgs                string `mapstructure:"prov-proxy-docker-run-args" toml:"prov-proxy-docker-run-args" json:"provProxyDockerRunArgs"`
	ProvProxTags                         string `mapstructure:"prov-proxy-tags" toml:"prov-proxy-tags" json:"provProxyTags"`
	// the configurator tags of each app type (cluster/configurator/module.go), as prov-db-tags and
	// prov-proxy-tags for the databases and the proxies
	ProvPostgresTags                          string            `mapstructure:"prov-postgres-tags" toml:"prov-postgres-tags" json:"provPostgresTags"`
	ProvPhpTags                               string            `mapstructure:"prov-php-tags" toml:"prov-php-tags" json:"provPhpTags"`
	ProvManticoreTags                         string            `mapstructure:"prov-manticore-tags" toml:"prov-manticore-tags" json:"provManticoreTags"`
	ProvClickhouseTags                        string            `mapstructure:"prov-clickhouse-tags" toml:"prov-clickhouse-tags" json:"provClickhouseTags"`
	ProvElasticsearchTags                     string            `mapstructure:"prov-elasticsearch-tags" toml:"prov-elasticsearch-tags" json:"provElasticsearchTags"`
	ProvKafkaTags                             string            `mapstructure:"prov-kafka-tags" toml:"prov-kafka-tags" json:"provKafkaTags"`
	ProvValkeyTags                            string            `mapstructure:"prov-valkey-tags" toml:"prov-valkey-tags" json:"provValkeyTags"`
	ProvMemcachedTags                         string            `mapstructure:"prov-memcached-tags" toml:"prov-memcached-tags" json:"provMemcachedTags"`
	ProvRabbitmqTags                          string            `mapstructure:"prov-rabbitmq-tags" toml:"prov-rabbitmq-tags" json:"provRabbitmqTags"`
	ProvSphinxAgents                          string            `mapstructure:"prov-sphinx-agents" toml:"prov-sphinx-agents" json:"provSphinxAgents"`
	ProvSphinxImg                             string            `mapstructure:"prov-sphinx-docker-img" toml:"prov-sphinx-docker-img" json:"provSphinxDockerImg"`
	ProvSphinxMem                             string            `measurement:"M,bytes,required" mapstructure:"prov-sphinx-memory" toml:"prov-sphinx-memory" json:"provSphinxMemory"`
	ProvSphinxDisk                            string            `measurement:"G,bytes,required" mapstructure:"prov-sphinx-disk-size" toml:"prov-sphinx-disk-size" json:"provSphinxDiskSize"`
	ProvSphinxCores                           string            `mapstructure:"prov-sphinx-cpu-cores" toml:"prov-sphinx-cpu-cores" json:"provSphinxCpuCores"`
	ProvSphinxMaxChildren                     string            `mapstructure:"prov-sphinx-max-childrens" toml:"prov-sphinx-max-childrens" json:"provSphinxMaxChildrens"`
	ProvSphinxDiskPool                        string            `mapstructure:"prov-sphinx-disk-pool" toml:"prov-sphinx-disk-pool" json:"provSphinxDiskPool"`
	ProvSphinxDiskFS                          string            `mapstructure:"prov-sphinx-disk-fs" toml:"prov-sphinx-disk-fs" json:"provSphinxDiskFs"`
	ProvSphinxDiskDevice                      string            `mapstructure:"prov-sphinx-disk-device" toml:"prov-sphinx-disk-device" json:"provSphinxDiskDevice"`
	ProvSphinxDiskType                        string            `mapstructure:"prov-sphinx-disk-type" toml:"prov-sphinx-disk-type" json:"provSphinxDiskType"`
	ProvSphinxTags                            string            `mapstructure:"prov-sphinx-tags" toml:"prov-sphinx-tags" json:"provSphinxTags"`
	ProvSphinxCron                            string            `mapstructure:"prov-sphinx-reindex-schedule" toml:"prov-sphinx-reindex-schedule" json:"provSphinxReindexSchedule"`
	ProvSphinxIndexName                       string            `mapstructure:"prov-sphinx-index-name" toml:"prov-sphinx-index-name" json:"provSphinxIndexName"`
	ProvSphinxIndexQuery                      string            `mapstructure:"prov-sphinx-index-query" toml:"prov-sphinx-index-query" json:"provSphinxIndexQuery"`
	ProvSphinxType                            string            `mapstructure:"prov-sphinx-service-type" toml:"prov-sphinx-service-type" json:"provSphinxServiceType"`
	ProvSSLCa                                 string            `mapstructure:"prov-tls-server-ca" toml:"prov-tls-server-ca" json:"provTlsServerCa"`
	ProvSSLCert                               string            `mapstructure:"prov-tls-server-cert" toml:"prov-tls-server-cert" json:"provTlsServerCert"`
	ProvSSLKey                                string            `mapstructure:"prov-tls-server-key" toml:"prov-tls-server-key" json:"provTlsServerKey"`
	ProvSSLCaUUID                             string            `mapstructure:"prov-tls-server-ca-uuid" toml:"-" json:"-"`
	ProvSSLCertUUID                           string            `mapstructure:"prov-tls-server-cert-uuid" toml:"-" json:"-"`
	ProvSSLKeyUUID                            string            `mapstructure:"prov-tls-server-key-uuid" toml:"-" json:"-"`
	ProvNetCNI                                bool              `mapstructure:"prov-net-cni" toml:"prov-net-cni" json:"provNetCni"`
	ProvNetCNICluster                         string            `mapstructure:"prov-net-cni-cluster" toml:"prov-net-cni-cluster" json:"provNetCniCluster"`
	ProvKubeImageForcePull                    bool              `mapstructure:"prov-kube-image-force-pull" toml:"prov-kube-image-force-pull" json:"provKubeImageForcePull"`
	ProvKubeStorageClass                      string            `mapstructure:"prov-kube-storage-class" toml:"prov-kube-storage-class" json:"provKubeStorageClass"`
	ProvKubeProxyStorageClass                 string            `mapstructure:"prov-kube-proxy-storage-class" toml:"prov-kube-proxy-storage-class" json:"provKubeProxyStorageClass"`
	ProvKubePVCLayout                         string            `mapstructure:"prov-kube-pvc-layout" toml:"prov-kube-pvc-layout" json:"provKubePvcLayout"` // layout of a database PVC created from now on: service-dirs-v1 (default) or legacy (#2395)
	ProvNetDockerRunArgs                      string            `mapstructure:"prov-net-docker-run-args" toml:"prov-net-docker-run-args" json:"provNetDockerRunArgs"`
	ProvDockerDaemonPrivate                   bool              `mapstructure:"prov-docker-daemon-private" toml:"prov-docker-daemon-private" json:"provDockerDaemonPrivate"`
	ProvServicePlan                           string            `mapstructure:"prov-service-plan" toml:"prov-service-plan" json:"provServicePlan"`
	ProvServicePlanRegistry                   string            `scope:"server" mapstructure:"prov-service-plan-registry" toml:"prov-service-plan-registry" json:"provServicePlanRegistry"`
	ProvServicePlanDbu                        int               `mapstructure:"prov-service-plan-dbu" toml:"prov-service-plan-dbu" json:"provServicePlanDbu"`
	ProvDbDbu                                 int               `mapstructure:"prov-db-dbu" toml:"prov-db-dbu" json:"provDbDbu"`
	ProvGatewayUnits                          int               `mapstructure:"prov-gateway-units" toml:"prov-gateway-units" json:"provGatewayUnits"`
	ProvDbBku                                 int               `mapstructure:"prov-db-bku" toml:"prov-db-bku" json:"provDbBku"`
	ProvServicePlanApu                        int               `mapstructure:"prov-service-plan-apu" toml:"prov-service-plan-apu" json:"provServicePlanApu"`
	ProvServicePlanBpu                        int               `mapstructure:"prov-service-plan-bpu" toml:"prov-service-plan-bpu" json:"provServicePlanBpu"`
	ProvServicePlanBku                        int               `mapstructure:"prov-service-plan-bku" toml:"prov-service-plan-bku" json:"provServicePlanBku"`
	ResourceManagerRatioDBU                   string            `scope:"server" mapstructure:"resource-manager-ratio-dbu" toml:"resource-manager-ratio-dbu" json:"resourceManagerRatioDbu"`
	ResourceManagerRatioAPU                   string            `scope:"server" mapstructure:"resource-manager-ratio-apu" toml:"resource-manager-ratio-apu" json:"resourceManagerRatioApu"`
	ResourceManagerRatioBKU                   string            `scope:"server" mapstructure:"resource-manager-ratio-bku" toml:"resource-manager-ratio-bku" json:"resourceManagerRatioBku"`
	ResourceManagerInfraQuotaPct              float64           `scope:"server" mapstructure:"resource-manager-infra-quota-pct" toml:"resource-manager-infra-quota-pct" json:"resourceManagerInfraQuotaPct"`
	ResourceManagerInfraCpuCores              float64           `scope:"server" mapstructure:"resource-manager-infra-cpu-cores" toml:"resource-manager-infra-cpu-cores" json:"resourceManagerInfraCpuCores"`
	ResourceManagerInfraMemoryMB              float64           `scope:"server" mapstructure:"resource-manager-infra-memory-mb" toml:"resource-manager-infra-memory-mb" json:"resourceManagerInfraMemoryMb"`
	ResourceManagerInfraDiskGB                float64           `scope:"server" mapstructure:"resource-manager-infra-disk-gb" toml:"resource-manager-infra-disk-gb" json:"resourceManagerInfraDiskGb"`
	ResourceManagerInfraIops                  float64           `scope:"server" mapstructure:"resource-manager-infra-iops" toml:"resource-manager-infra-iops" json:"resourceManagerInfraIops"`
	ResourceManagerInfraNetworkMbps           float64           `scope:"server" mapstructure:"resource-manager-infra-network-mbps" toml:"resource-manager-infra-network-mbps" json:"resourceManagerInfraNetworkMbps"`
	ResourceManagerDiscoveredCpuCores         float64           `scope:"server" mapstructure:"resource-manager-discovered-cpu-cores" toml:"resource-manager-discovered-cpu-cores" json:"resourceManagerDiscoveredCpuCores"`
	ResourceManagerDiscoveredMemoryMB         float64           `scope:"server" mapstructure:"resource-manager-discovered-memory-mb" toml:"resource-manager-discovered-memory-mb" json:"resourceManagerDiscoveredMemoryMb"`
	ResourceManagerDiscoveredInterval         int               `scope:"server" mapstructure:"resource-manager-discovered-interval" toml:"resource-manager-discovered-interval" json:"resourceManagerDiscoveredInterval"`
	ResourceManagerSmtGain                    float64           `scope:"server" mapstructure:"resource-manager-smt-gain" toml:"resource-manager-smt-gain" json:"resourceManagerSmtGain"`
	// the client's pre and post scripts around each orchestrator action (prov-<type>-<action>-pre-script,
	// -post-script): ProvActionScriptKeys, cluster/prov_action_scripts.go. The legacy prov-db-bootstrap-script,
	// -cleanup-script, -start-script, -stop-script (and prov-proxy-*) are aliases of the post scripts.
	ProvDbProvisionPreScript                  string            `mapstructure:"prov-db-provision-pre-script" toml:"prov-db-provision-pre-script" json:"provDbProvisionPreScript"`
	ProvDbProvisionPostScript                 string            `mapstructure:"prov-db-provision-post-script" toml:"prov-db-provision-post-script" json:"provDbProvisionPostScript"`
	ProvDbUnprovisionPreScript                string            `mapstructure:"prov-db-unprovision-pre-script" toml:"prov-db-unprovision-pre-script" json:"provDbUnprovisionPreScript"`
	ProvDbUnprovisionPostScript               string            `mapstructure:"prov-db-unprovision-post-script" toml:"prov-db-unprovision-post-script" json:"provDbUnprovisionPostScript"`
	ProvDbStartPreScript                      string            `mapstructure:"prov-db-start-pre-script" toml:"prov-db-start-pre-script" json:"provDbStartPreScript"`
	ProvDbStartPostScript                     string            `mapstructure:"prov-db-start-post-script" toml:"prov-db-start-post-script" json:"provDbStartPostScript"`
	ProvDbStopPreScript                       string            `mapstructure:"prov-db-stop-pre-script" toml:"prov-db-stop-pre-script" json:"provDbStopPreScript"`
	ProvDbStopPostScript                      string            `mapstructure:"prov-db-stop-post-script" toml:"prov-db-stop-post-script" json:"provDbStopPostScript"`
	ProvDbRestartPreScript                    string            `mapstructure:"prov-db-restart-pre-script" toml:"prov-db-restart-pre-script" json:"provDbRestartPreScript"`
	ProvDbRestartPostScript                   string            `mapstructure:"prov-db-restart-post-script" toml:"prov-db-restart-post-script" json:"provDbRestartPostScript"`
	ProvDbFreezePreScript                     string            `mapstructure:"prov-db-freeze-pre-script" toml:"prov-db-freeze-pre-script" json:"provDbFreezePreScript"`
	ProvDbFreezePostScript                    string            `mapstructure:"prov-db-freeze-post-script" toml:"prov-db-freeze-post-script" json:"provDbFreezePostScript"`
	ProvDbUnfreezePreScript                   string            `mapstructure:"prov-db-unfreeze-pre-script" toml:"prov-db-unfreeze-pre-script" json:"provDbUnfreezePreScript"`
	ProvDbUnfreezePostScript                  string            `mapstructure:"prov-db-unfreeze-post-script" toml:"prov-db-unfreeze-post-script" json:"provDbUnfreezePostScript"`
	ProvDbUpdateConfigPreScript               string            `mapstructure:"prov-db-update-config-pre-script" toml:"prov-db-update-config-pre-script" json:"provDbUpdateConfigPreScript"`
	ProvDbUpdateConfigPostScript              string            `mapstructure:"prov-db-update-config-post-script" toml:"prov-db-update-config-post-script" json:"provDbUpdateConfigPostScript"`
	ProvDbUpgradePreScript                    string            `mapstructure:"prov-db-upgrade-pre-script" toml:"prov-db-upgrade-pre-script" json:"provDbUpgradePreScript"`
	ProvDbUpgradePostScript                   string            `mapstructure:"prov-db-upgrade-post-script" toml:"prov-db-upgrade-post-script" json:"provDbUpgradePostScript"`
	ProvProxyProvisionPreScript               string            `mapstructure:"prov-proxy-provision-pre-script" toml:"prov-proxy-provision-pre-script" json:"provProxyProvisionPreScript"`
	ProvProxyProvisionPostScript              string            `mapstructure:"prov-proxy-provision-post-script" toml:"prov-proxy-provision-post-script" json:"provProxyProvisionPostScript"`
	ProvProxyUnprovisionPreScript             string            `mapstructure:"prov-proxy-unprovision-pre-script" toml:"prov-proxy-unprovision-pre-script" json:"provProxyUnprovisionPreScript"`
	ProvProxyUnprovisionPostScript            string            `mapstructure:"prov-proxy-unprovision-post-script" toml:"prov-proxy-unprovision-post-script" json:"provProxyUnprovisionPostScript"`
	ProvProxyStartPreScript                   string            `mapstructure:"prov-proxy-start-pre-script" toml:"prov-proxy-start-pre-script" json:"provProxyStartPreScript"`
	ProvProxyStartPostScript                  string            `mapstructure:"prov-proxy-start-post-script" toml:"prov-proxy-start-post-script" json:"provProxyStartPostScript"`
	ProvProxyStopPreScript                    string            `mapstructure:"prov-proxy-stop-pre-script" toml:"prov-proxy-stop-pre-script" json:"provProxyStopPreScript"`
	ProvProxyStopPostScript                   string            `mapstructure:"prov-proxy-stop-post-script" toml:"prov-proxy-stop-post-script" json:"provProxyStopPostScript"`
	ProvAppProvisionPreScript                 string            `mapstructure:"prov-app-provision-pre-script" toml:"prov-app-provision-pre-script" json:"provAppProvisionPreScript"`
	ProvAppProvisionPostScript                string            `mapstructure:"prov-app-provision-post-script" toml:"prov-app-provision-post-script" json:"provAppProvisionPostScript"`
	ProvAppUnprovisionPreScript               string            `mapstructure:"prov-app-unprovision-pre-script" toml:"prov-app-unprovision-pre-script" json:"provAppUnprovisionPreScript"`
	ProvAppUnprovisionPostScript              string            `mapstructure:"prov-app-unprovision-post-script" toml:"prov-app-unprovision-post-script" json:"provAppUnprovisionPostScript"`
	ProvAppStartPreScript                     string            `mapstructure:"prov-app-start-pre-script" toml:"prov-app-start-pre-script" json:"provAppStartPreScript"`
	ProvAppStartPostScript                    string            `mapstructure:"prov-app-start-post-script" toml:"prov-app-start-post-script" json:"provAppStartPostScript"`
	ProvAppStopPreScript                      string            `mapstructure:"prov-app-stop-pre-script" toml:"prov-app-stop-pre-script" json:"provAppStopPreScript"`
	ProvAppStopPostScript                     string            `mapstructure:"prov-app-stop-post-script" toml:"prov-app-stop-post-script" json:"provAppStopPostScript"`
	ProvAppRestartPreScript                   string            `mapstructure:"prov-app-restart-pre-script" toml:"prov-app-restart-pre-script" json:"provAppRestartPreScript"`
	ProvAppRestartPostScript                  string            `mapstructure:"prov-app-restart-post-script" toml:"prov-app-restart-post-script" json:"provAppRestartPostScript"`
	ProvAppUpdateConfigPreScript              string            `mapstructure:"prov-app-update-config-pre-script" toml:"prov-app-update-config-pre-script" json:"provAppUpdateConfigPreScript"`
	ProvAppUpdateConfigPostScript             string            `mapstructure:"prov-app-update-config-post-script" toml:"prov-app-update-config-post-script" json:"provAppUpdateConfigPostScript"`
	ProvAppReloadPreScript                    string            `mapstructure:"prov-app-reload-pre-script" toml:"prov-app-reload-pre-script" json:"provAppReloadPreScript"`
	ProvAppReloadPostScript                   string            `mapstructure:"prov-app-reload-post-script" toml:"prov-app-reload-post-script" json:"provAppReloadPostScript"`
	ProvHostProvisionPreScript                string            `mapstructure:"prov-host-provision-pre-script" toml:"prov-host-provision-pre-script" json:"provHostProvisionPreScript"`
	ProvHostProvisionPostScript               string            `mapstructure:"prov-host-provision-post-script" toml:"prov-host-provision-post-script" json:"provHostProvisionPostScript"`
	ProvHostUnprovisionPreScript              string            `mapstructure:"prov-host-unprovision-pre-script" toml:"prov-host-unprovision-pre-script" json:"provHostUnprovisionPreScript"`
	ProvHostUnprovisionPostScript             string            `mapstructure:"prov-host-unprovision-post-script" toml:"prov-host-unprovision-post-script" json:"provHostUnprovisionPostScript"`
	ProvHostStartPreScript                    string            `mapstructure:"prov-host-start-pre-script" toml:"prov-host-start-pre-script" json:"provHostStartPreScript"`
	ProvHostStartPostScript                   string            `mapstructure:"prov-host-start-post-script" toml:"prov-host-start-post-script" json:"provHostStartPostScript"`
	ProvHostStopPreScript                     string            `mapstructure:"prov-host-stop-pre-script" toml:"prov-host-stop-pre-script" json:"provHostStopPreScript"`
	ProvHostStopPostScript                    string            `mapstructure:"prov-host-stop-post-script" toml:"prov-host-stop-post-script" json:"provHostStopPostScript"`
	ProvHostRebootPreScript                   string            `mapstructure:"prov-host-reboot-pre-script" toml:"prov-host-reboot-pre-script" json:"provHostRebootPreScript"`
	ProvHostRebootPostScript                  string            `mapstructure:"prov-host-reboot-post-script" toml:"prov-host-reboot-post-script" json:"provHostRebootPostScript"`
	ProvDbStartFetchConfig                    bool              `mapstructure:"prov-db-start-fetch-config" toml:"prov-db-start-fetch-config" json:"provDbStartFetchConfig"`
	ProvProxyStartFetchConfig                 bool              `mapstructure:"prov-proxy-start-fetch-config" toml:"prov-proxy-start-fetch-config" json:"provProxyStartFetchConfig"`
	ProvProxySingleFailover                   bool              `mapstructure:"prov-proxy-single-failover" toml:"prov-proxy-single-failover" json:"provProxySingleFailover"`
	ProvDbActionScript                        string            `mapstructure:"prov-db-action-script" toml:"prov-db-action-script" json:"provDbActionScript"`
	ProvProxyActionScript                     string            `mapstructure:"prov-proxy-action-script" toml:"prov-proxy-action-script" json:"provProxyActionScript"`
	ProvAppActionScript                       string            `mapstructure:"prov-app-action-script" toml:"prov-app-action-script" json:"provAppActionScript"`
	ProvDBCompliance                          string            `mapstructure:"prov-db-compliance" toml:"prov-db-compliance" json:"provDBCompliance"`
	ProvProxyCompliance                       string            `mapstructure:"prov-proxy-compliance" toml:"prov-proxy-compliance" json:"provProxyCompliance"`
	ProvAutoUpdateCompliance                  bool              `mapstructure:"prov-auto-update-compliance" toml:"prov-auto-update-compliance" json:"provAutoUpdateCompliance"`
	ProvDBComplianceAutoAgree                 bool              `mapstructure:"prov-db-compliance-auto-agree" toml:"prov-db-compliance-auto-agree" json:"provDbComplianceAutoAgree"`
	ProvDBCreateReplicationUser               bool              `mapstructure:"prov-db-create-replication-user" toml:"prov-db-create-replication-user" json:"provDbCreateReplicationUser"`
	ProvDockerRegistryCredentials             string            `secret:"true" mapstructure:"prov-docker-registry-credentials" toml:"prov-docker-registry-credentials" json:"provDockerRegistryCredentials"`
	AppOn                                     bool              `mapstructure:"app" toml:"app" json:"app"`
	AppHosts                                  string            `mapstructure:"app-hosts" toml:"app-hosts" json:"appHosts"`
	AppHostsIPV6                              string            `mapstructure:"app-hosts-ipv6" toml:"app-hosts-ipv6" json:"appHostsIpv6"`
	AppErrorDebounceThreshold                 int               `mapstructure:"app-error-debounce-threshold" toml:"app-error-debounce-threshold" json:"appErrorDebounceThreshold"`
	MonitorAppProduct                         bool              `mapstructure:"monitor-app-product" toml:"monitor-app-product" json:"monitorAppProduct"` // the product monitor plugins of the apps (app-monitor-mode redis, memcached...); off: the apps are probed on their port
	AppRefreshConcurrency                     int               `mapstructure:"app-refresh-concurrency" toml:"app-refresh-concurrency" json:"appRefreshConcurrency"`
	ProvAppMem                                string            `measurement:"M,bytes,required" mapstructure:"prov-app-memory" toml:"prov-app-memory" json:"provAppMemory" groups:"apps"`
	ProvAppStartTimeout                       string            `mapstructure:"prov-app-start-timeout" toml:"prov-app-start-timeout" json:"provAppStartTimeout" groups:"apps"`
	ProvDbStartTimeout                        string            `mapstructure:"prov-db-start-timeout" toml:"prov-db-start-timeout" json:"provDbStartTimeout"`
	ProvProxyStartTimeout                     string            `mapstructure:"prov-proxy-start-timeout" toml:"prov-proxy-start-timeout" json:"provProxyStartTimeout"`
	ProvAppDisk                               string            `measurement:"G,bytes,required" mapstructure:"prov-app-disk-size" toml:"prov-app-disk-size" json:"provAppDiskSize" groups:"apps"`
	ProvAppCpuCores                           string            `mapstructure:"prov-app-cpu-cores" toml:"prov-app-cpu-cores" json:"provAppCpuCores" groups:"apps"`
	ProvAppAgents                             string            `mapstructure:"prov-app-agents" toml:"prov-app-agents" json:"provAppAgents" groups:"apps"`
	ProvAppHATopology                         string            `mapstructure:"prov-app-ha-topology" toml:"prov-app-ha-topology" json:"provAppHaTopology" groups:"apps"`
	ProvAppVolumePools                        string            `mapstructure:"prov-app-volume-pools" toml:"prov-app-volume-pools" json:"provAppVolumePools" groups:"apps"`
	ProvAppSizingMode                         string            `mapstructure:"prov-app-sizing-mode" toml:"prov-app-sizing-mode" json:"provAppSizingMode" groups:"apps"`
	ProvAppTemplateRepo                       string            `mapstructure:"prov-app-template-repo" toml:"prov-app-template-repo" json:"provAppTemplateRepo" groups:"apps"`
	ProvAppTemplateRepoBranch                 string            `mapstructure:"prov-app-template-repo-branch" toml:"prov-app-template-repo-branch" json:"provAppTemplateRepoBranch" groups:"apps"`
	ProvAppTemplateRepoUser                   string            `mapstructure:"prov-app-template-repo-user" toml:"prov-app-template-repo-user" json:"provAppTemplateRepoUser" groups:"apps"`
	ProvAppTemplateRepoPassword               string            `secret:"true" mapstructure:"prov-app-template-repo-password" toml:"prov-app-template-repo-password" json:"provAppTemplateRepoPassword" groups:"apps"`
	ProvAppTemplateRepoTimeout                int               `mapstructure:"prov-app-template-repo-timeout" toml:"prov-app-template-repo-timeout" json:"provAppTemplateRepoTimeout" groups:"apps"`
	ProvAppTemplateRepoAllowOverride          bool              `scope:"server" mapstructure:"prov-app-template-repo-allow-override" toml:"prov-app-template-repo-allow-override" json:"provAppTemplateRepoAllowOverride"`
	ProvAppDockerRuntime                      string            `scope:"server" mapstructure:"prov-app-docker-runtime" toml:"prov-app-docker-runtime" json:"provAppDockerRuntime"` // docker runtime of the containers that run a client app image: auto (runsc-hostnet on a Cloud18 instance, none otherwise), none or empty (off), or a runtime name registered on the nodes
	ProvAppDockerTrusted                      string            `scope:"server" mapstructure:"prov-app-docker-trusted" toml:"prov-app-docker-trusted" json:"provAppDockerTrusted"` // comma list of app ids (ap<n>) trusted by the instance admin: their containers run under the node's default runtime, never prov-app-docker-runtime
	ProvAppDockerNofile                       int               `scope:"server" mapstructure:"prov-app-docker-nofile" toml:"prov-app-docker-nofile" json:"provAppDockerNofile"`    // the open files (soft and hard) of a database or storage app (app-stateful) under the node's runtime, 0 the node's
	ProvAppIPv6Forward                        bool              `mapstructure:"prov-app-ipv6-forward" toml:"prov-app-ipv6-forward" json:"provAppIpv6Forward"`                      // the IPv6 forward sidecar of the apps that set app-ipv6-forward-ports (an image that listens on IPv4 only, on an IPv6-only network); off: no app of the cluster gets it
	TemplateVariableMaxDepth                  int               `mapstructure:"template-var-max-depth" toml:"template-var-max-depth" json:"templateVarMaxDepth"`
	TemplateStrict                            bool              `mapstructure:"template-strict" toml:"template-strict" json:"templateStrict"`
	APIUsers                                  string            `secret:"true" scope:"server" mapstructure:"api-credentials" toml:"api-credentials" json:"apiCredentials"`
	APIUsersExternal                          string            `secret:"true" mapstructure:"api-credentials-external" toml:"api-credentials-external" json:"apiCredentialsExternal"`
	APIUsersACLAllow                          string            `scope:"server" mapstructure:"api-credentials-acl-allow" toml:"api-credentials-acl-allow" json:"apiCredentialsACLAllow"`
	APIUsersACLAllowExternal                  string            `mapstructure:"api-credentials-acl-allow-external" toml:"api-credentials-acl-allow-external" json:"apiCredentialsACLAllowExternal"`
	APIUsersACLDiscard                        string            `scope:"server" mapstructure:"api-credentials-acl-discard" toml:"api-credentials-acl-discard" json:"apiCredentialsACLDiscard"`
	APIUsersACLDiscardExternal                string            `mapstructure:"api-credentials-acl-discard-external" toml:"api-credentials-acl-discard-external" json:"apiCredentialsACLDiscardExternal"`
	APISecureConfig                           bool              `mapstructure:"api-credentials-secure-config" toml:"api-credentials-secure-config" json:"apiCredentialsSecureConfig"`
	APIAutologin                              bool              `scope:"server" mapstructure:"api-autologin" toml:"api-autologin" json:"apiAutologin"`
	APIAutologinUser                          string            `scope:"server" mapstructure:"api-autologin-user" toml:"api-autologin-user" json:"apiAutologinUser"`
	APIDashboardUser                          string            `scope:"server" mapstructure:"api-dashboard-user" toml:"api-dashboard-user" json:"apiDashboardUser"`
	APITrustedNetworks                        string            `scope:"server" mapstructure:"api-trusted-networks" toml:"api-trusted-networks" json:"apiTrustedNetworks"`
	APIPort                                   string            `scope:"server" mapstructure:"api-port" toml:"api-port" json:"apiPort"`
	APIBind                                   string            `scope:"server" mapstructure:"api-bind" toml:"api-bind" json:"apiBind"`
	APIPublicURL                              string            `scope:"server" mapstructure:"api-public-url" toml:"api-public-url" json:"apiPublicUrl"`
	APIHttpsBind                              bool              `scope:"server" mapstructure:"api-https-bind" toml:"api-secure" json:"apiHttpsBind"`
	APIErrorSuppress                          bool              `scope:"server" mapstructure:"api-error-suppress" toml:"api-error-suppress" json:"apiErrorSuppress"`
	APIErrorLimit                             int               `scope:"server" mapstructure:"api-error-limit" toml:"api-error-limit" json:"apiErrorLimit"`
	APIErrorLimitDuration                     int               `scope:"server" mapstructure:"api-error-limit-duration" toml:"api-error-limit-duration" json:"apiErrorLimitDuration"`
	APIErrorDisregardPort                     bool              `scope:"server" mapstructure:"api-error-disregard-port" toml:"api-error-disregard-port" json:"apiErrorDisregardPort"`
	AlertScript                               string            `mapstructure:"alert-script" toml:"alert-script" json:"alertScript"`
	ConfigFile                                string            `mapstructure:"config" toml:"-" json:"-"`
	MonitorScheduler                          bool              `mapstructure:"monitoring-scheduler" toml:"monitoring-scheduler" json:"monitoringScheduler"`
	SchedulerReceiverPorts                    string            `mapstructure:"scheduler-db-servers-receiver-ports" toml:"scheduler-db-servers-receiver-ports" json:"schedulerDbServersReceiverPorts"`
	SchedulerSenderPorts                      string            `mapstructure:"scheduler-db-servers-sender-ports" toml:"scheduler-db-servers-sender-ports" json:"schedulerDbServersSenderPorts"`
	SchedulerReceiverUseSSL                   bool              `mapstructure:"scheduler-db-servers-receiver-use-ssl" toml:"scheduler-db-servers-receiver-use-ssl" json:"schedulerDbServersReceiverUseSSL"`
	SchedulerBackupLogical                    bool              `mapstructure:"scheduler-db-servers-logical-backup" toml:"scheduler-db-servers-logical-backup" json:"schedulerDbServersLogicalBackup"`
	SchedulerBackupPhysical                   bool              `mapstructure:"scheduler-db-servers-physical-backup" toml:"scheduler-db-servers-physical-backup" json:"schedulerDbServersPhysicalBackup"`
	SchedulerDatabaseLogs                     bool              `mapstructure:"scheduler-db-servers-logs" toml:"scheduler-db-servers-logs" json:"schedulerDbServersLogs"`
	SchedulerDatabaseOptimize                 bool              `mapstructure:"scheduler-db-servers-optimize" toml:"scheduler-db-servers-optimize" json:"schedulerDbServersOptimize"`
	SchedulerDatabaseAnalyze                  bool              `mapstructure:"scheduler-db-servers-analyze" toml:"scheduler-db-servers-analyze" json:"schedulerDbServersAnalyze"`
	SchedulerAlertDisable                     bool              `mapstructure:"scheduler-alert-disable" toml:"scheduler-alert-disable" json:"schedulerAlertDisable"`
	SchedulerAlertDisableCron                 string            `mapstructure:"scheduler-alert-disable-cron" toml:"scheduler-alert-disable-cron" json:"schedulerAlertDisableCron"`
	SchedulerAlertDisableTime                 int               `mapstructure:"scheduler-alert-disable-time" toml:"scheduler-alert-disable-time" json:"schedulerAlertDisableTime"`
	OptimizeUseSQL                            bool              `mapstructure:"optimize-use-sql" toml:"optimize-use-sql" json:"optimizeUseSql"`
	AnalyzeUseSQL                             bool              `mapstructure:"analyze-use-sql" toml:"analyze-use-sql" json:"analyzeUseSql"`
	AnalyzeUsePersistent                      bool              `mapstructure:"analyze-use-persistent" toml:"analyze-use-persistent" json:"analyzeUsePersistent"`
	BackupConcurrentSlots                     int               `scope:"server" mapstructure:"backup-concurrent-slots" toml:"backup-concurrent-slots" json:"backupConcurrentSlots"`
	BackupLogicalCron                         string            `mapstructure:"scheduler-db-servers-logical-backup-cron" toml:"scheduler-db-servers-logical-backup-cron" json:"schedulerDbServersLogicalBackupCron"`
	BackupPhysicalCron                        string            `mapstructure:"scheduler-db-servers-physical-backup-cron" toml:"scheduler-db-servers-physical-backup-cron" json:"schedulerDbServersPhysicalBackupCron"`
	BackupDatabaseLogCron                     string            `mapstructure:"scheduler-db-servers-logs-cron" toml:"scheduler-db-servers-logs-cron" json:"schedulerDbServersLogsCron"`
	BackupDatabaseOptimizeCron                string            `mapstructure:"scheduler-db-servers-optimize-cron" toml:"scheduler-db-servers-optimize-cron" json:"schedulerDbServersOptimizeCron"`
	BackupDatabaseAnalyzeCron                 string            `mapstructure:"scheduler-db-servers-analyze-cron" toml:"scheduler-db-servers-analyze-cron" json:"schedulerDbServersAnalyzeCron"`
	BackupSaveScript                          string            `mapstructure:"backup-save-script" toml:"backup-save-script" json:"backupSaveScript"`
	BackupLoadScript                          string            `mapstructure:"backup-load-script" toml:"backup-load-script" json:"backupLoadScript"`
	BackupLogicalPostScript                   string            `mapstructure:"backup-logical-post-script" toml:"backup-logical-post-script" json:"backupLogicalPostScript"`
	BackupPhysicalPostScript                  string            `mapstructure:"backup-physical-post-script" toml:"backup-physical-post-script" json:"backupPhysicalPostScript"`
	CompressBackups                           bool              `mapstructure:"compress-backups" toml:"compress-backups" json:"compressBackups"`
	CompressBackupsCompressionLevel           int               `mapstructure:"compress-backups-compression-level" toml:"compress-backups-compression-level" json:"compressBackupsCompressionLevel"`
	CompressBackupsParallelBlocks             int               `mapstructure:"compress-backups-parallel-blocks" toml:"compress-backups-parallel-blocks" json:"compressBackupsParallelBlocks"`
	CompressBackupsDecompressBufferSize       int               `mapstructure:"compress-backups-decompress-buffer-size" toml:"compress-backups-decompress-buffer-size" json:"compressBackupsDecompressBufferSize"`
	CompressBackupsLogical                    string            `mapstructure:"compress-backups-logical" toml:"compress-backups-logical" json:"compressBackupsLogical"`
	CompressBackupsPhysical                   string            `mapstructure:"compress-backups-physical" toml:"compress-backups-physical" json:"compressBackupsPhysical"`
	BackupReseedRemoteDecompress              bool              `mapstructure:"backup-reseed-remote-decompress" toml:"backup-reseed-remote-decompress" json:"backupReseedRemoteDecompress"`
	BackupSplitMysqlUser                      bool              `mapstructure:"backup-split-mysql-user" toml:"backup-split-mysql-user" json:"backupSplitMysqlUser"`
	BackupRestoreMysqlUser                    bool              `mapstructure:"backup-restore-mysql-user" toml:"backup-restore-mysql-user" json:"backupRestoreMysqlUser"`
	BackupSplitdumpFileSize                   string            `mapstructure:"backup-splitdump-file-size" toml:"backup-splitdump-file-size" json:"backupSplitdumpFileSize"`
	BackupCheckFreeSpace                      bool              `mapstructure:"backup-check-free-space" toml:"backup-check-free-space" json:"backupCheckFreeSpace"`
	BackupDiskTresholdWarn                    int               `mapstructure:"backup-disk-treshold-warn" toml:"backup-disk-treshold-warn" json:"backupDiskTresholdWarn"`
	BackupDiskTresholdCrit                    int               `mapstructure:"backup-disk-treshold-crit" toml:"backup-disk-treshold-crit" json:"backupDiskTresholdCrit"`
	BackupEstimateSize                        bool              `mapstructure:"backup-estimate-size" toml:"backup-estimate-size" json:"backupEstimateSize"`
	BackupEstimateSizePercentage              int               `mapstructure:"backup-estimate-size-percentage" toml:"backup-estimate-size-percentage" json:"backupEstimateSizePercentage"`
	BackupGrowthPercentage                    int               `mapstructure:"backup-growth-percentage" toml:"backup-growth-percentage" json:"backupGrowthPercentage"`
	BackupEncryption                          bool              `mapstructure:"backup-encryption" toml:"backup-encryption" json:"backupEncryption"`
	SchedulerDatabaseLogsTableRotate          bool              `mapstructure:"scheduler-db-servers-logs-table-rotate" toml:"scheduler-db-servers-logs-table-rotate" json:"schedulerDbServersLogsTableRotate"`
	SchedulerDatabaseLogsTableRotateCron      string            `mapstructure:"scheduler-db-servers-logs-table-rotate-cron" toml:"scheduler-db-servers-logs-table-rotate-cron" json:"schedulerDbServersLogsTableRotateCron"`
	SchedulerMaintenanceDatabaseLogsTableKeep int               `mapstructure:"scheduler-db-servers-logs-table-keep" toml:"scheduler-db-servers-logs-table-keep" json:"schedulerDatabaseLogsTableKeep"`
	SchedulerSLARotateCron                    string            `mapstructure:"scheduler-sla-rotate-cron" toml:"scheduler-sla-rotate-cron" json:"schedulerSlaRotateCron"`
	SchedulerRollingRestart                   bool              `mapstructure:"scheduler-rolling-restart" toml:"scheduler-rolling-restart" json:"schedulerRollingRestart"`
	SchedulerRollingRestartCron               string            `mapstructure:"scheduler-rolling-restart-cron" toml:"scheduler-rolling-restart-cron" json:"schedulerRollingRestartCron"`
	SchedulerRollingReprov                    bool              `mapstructure:"scheduler-rolling-reprov" toml:"scheduler-rolling-reprov" json:"schedulerRollingReprov"`
	SchedulerRollingReprovCron                string            `mapstructure:"scheduler-rolling-reprov-cron" toml:"scheduler-rolling-reprov-cron" json:"schedulerRollingReprovCron"`
	SchedulerRotatePasswords                  bool              `mapstructure:"scheduler-rotate-passwords" toml:"scheduler-rotate-passwords" json:"schedulerRotatePasswords"`
	SchedulerRotatePasswordsCron              string            `mapstructure:"scheduler-rotate-passwords-cron" toml:"scheduler-rotate-passwords-cron" json:"schedulerRotatePasswordsCron"`
	SchedulerJobsSSH                          bool              `mapstructure:"scheduler-jobs-ssh" toml:"scheduler-jobs-ssh" json:"schedulerJobsSsh"`
	SchedulerJobsSSHCron                      string            `mapstructure:"scheduler-jobs-ssh-cron" toml:"scheduler-jobs-ssh-cron" json:"schedulerJobsSshCron"`
	SchedulerJobsMode                         string            `mapstructure:"scheduler-jobs-mode" toml:"scheduler-jobs-mode" json:"schedulerJobsMode"`
	SchedulerJobsExecRemote                   string            `mapstructure:"scheduler-jobs-exec-remote" toml:"scheduler-jobs-exec-remote" json:"schedulerJobsExecRemote"`
	SchedulerJobsExecOverrides                map[TaskName]bool `json:"-" toml:"-" mapstructure:"-"` // parsed from SchedulerJobsExecRemote
	Backup                                    bool              `mapstructure:"backup" toml:"backup" json:"backup"`
	BackupLogicalType                         string            `mapstructure:"backup-logical-type" toml:"backup-logical-type" json:"backupLogicalType"`
	BackupLogicalLoadThreads                  int               `mapstructure:"backup-logical-load-threads" toml:"backup-logical-load-threads" json:"backupLogicalLoadThreads"`
	BackupLogicalDumpThreads                  int               `mapstructure:"backup-logical-dump-threads" toml:"backup-logical-dump-threads" json:"backupLogicalDumpThreads"`
	BackupLogicalDumpSystemTables             bool              `mapstructure:"backup-logical-dump-system-tables" toml:"backup-logical-dump-system-tables" json:"backupLogicalDumpSystemTables"`
	BackupLogicalRemotePickupTimeout          int               `mapstructure:"backup-logical-remote-pickup-timeout" toml:"backup-logical-remote-pickup-timeout" json:"backupLogicalRemotePickupTimeout"`
	BackupLogicalRemoteReportTimeout          int               `mapstructure:"backup-logical-remote-report-timeout" toml:"backup-logical-remote-report-timeout" json:"backupLogicalRemoteReportTimeout"`
	BackupLogicalRemoteArmTimeout             int               `mapstructure:"backup-logical-remote-arm-timeout" toml:"backup-logical-remote-arm-timeout" json:"backupLogicalRemoteArmTimeout"`
	BackupPhysicalType                        string            `mapstructure:"backup-physical-type" toml:"backup-physical-type" json:"backupPhysicalType"`
	BackupKeepUntilValid                      bool              `mapstructure:"backup-keep-until-valid" toml:"backup-keep-until-valid" json:"backupKeepUntilValid"`
	BackupKeepLast                            int               `mapstructure:"backup-keep-last" toml:"backup-keep-last" json:"backupKeepLast"`
	BackupKeepHourly                          int               `mapstructure:"backup-keep-hourly" toml:"backup-keep-hourly" json:"backupKeepHourly"`
	BackupKeepDaily                           int               `mapstructure:"backup-keep-daily" toml:"backup-keep-daily" json:"backupKeepDaily"`
	BackupKeepWeekly                          int               `mapstructure:"backup-keep-weekly" toml:"backup-keep-weekly" json:"backupKeepWeekly"`
	BackupKeepMonthly                         int               `mapstructure:"backup-keep-monthly" toml:"backup-keep-monthly" json:"backupKeepMonthly"`
	BackupKeepYearly                          int               `mapstructure:"backup-keep-yearly" toml:"backup-keep-yearly" json:"backupKeepYearly"`
	BackupSnapshot                            bool              `mapstructure:"backup-snapshot" toml:"backup-snapshot" json:"backupSnapshot"`
	BackupSnapshotPlugin                      string            `mapstructure:"backup-snapshot-plugin" toml:"backup-snapshot-plugin" json:"backupSnapshotPlugin"`
	BackupSnapshotTarget                      string            `mapstructure:"backup-snapshot-target" toml:"backup-snapshot-target" json:"backupSnapshotTarget"`
	BackupSnapshotKeep                        int               `mapstructure:"backup-snapshot-keep" toml:"backup-snapshot-keep" json:"backupSnapshotKeep"`
	BackupSnapshotLVMSize                     string            `mapstructure:"backup-snapshot-lvm-size" toml:"backup-snapshot-lvm-size" json:"backupSnapshotLvmSize"`
	BackupSnapshotScript                      string            `mapstructure:"backup-snapshot-script" toml:"backup-snapshot-script" json:"backupSnapshotScript"`
	BackupSnapshotTimeout                     int               `mapstructure:"backup-snapshot-timeout" toml:"backup-snapshot-timeout" json:"backupSnapshotTimeout"`
	BackupSnapshotUnmount                     bool              `mapstructure:"backup-snapshot-unmount" toml:"backup-snapshot-unmount" json:"backupSnapshotUnmount"`
	BackupKeepWithin                          string            `mapstructure:"backup-keep-within" toml:"backup-keep-within" json:"backupKeepWithin"`
	BackupKeepWithinHourly                    string            `mapstructure:"backup-keep-within-hourly" toml:"backup-keep-within-hourly" json:"backupKeepWithinHourly"`
	BackupKeepWithinDaily                     string            `mapstructure:"backup-keep-within-daily" toml:"backup-keep-within-daily" json:"backupKeepWithinDaily"`
	BackupKeepWithinWeekly                    string            `mapstructure:"backup-keep-within-weekly" toml:"backup-keep-within-weekly" json:"backupKeepWithinWeekly"`
	BackupKeepWithinMonthly                   string            `mapstructure:"backup-keep-within-monthly" toml:"backup-keep-within-monthly" json:"backupKeepWithinMonthly"`
	BackupKeepWithinYearly                    string            `mapstructure:"backup-keep-within-yearly" toml:"backup-keep-within-yearly" json:"backupKeepWithinYearly"`
	BackupKeepTagPolicies                     string            `mapstructure:"backup-keep-tag-policies" toml:"backup-keep-tag-policies" json:"backupKeepTagPolicies"`
	BackupArchivePurgeTrigger                 string            `mapstructure:"backup-archive-purge-trigger" toml:"backup-archive-purge-trigger" json:"backupArchivePurgeTrigger"`
	BackupArchivePurgeCron                    string            `mapstructure:"scheduler-archive-purge-cron" toml:"scheduler-archive-purge-cron" json:"schedulerArchivePurgeCron"`
	BackupResticTags                          string            `mapstructure:"backup-restic-tags" toml:"backup-restic-tags" json:"backupResticTags"`
	BackupResticHost                          string            `mapstructure:"backup-restic-host" toml:"backup-restic-host" json:"backupResticHost"`
	BackupResticPurgeGroupBy                  string            `mapstructure:"backup-restic-purge-group-by" toml:"backup-restic-purge-group-by" json:"backupResticPurgeGroupBy"`
	BackupResticPurgeKeepTag                  string            `mapstructure:"backup-restic-purge-keep-tag" toml:"backup-restic-purge-keep-tag" json:"backupResticPurgeKeepTag"`
	BackupResticPurgeHost                     string            `mapstructure:"backup-restic-purge-host" toml:"backup-restic-purge-host" json:"backupResticPurgeHost"`
	BackupResticPurgeTag                      string            `mapstructure:"backup-restic-purge-tag" toml:"backup-restic-purge-tag" json:"backupResticPurgeTag"`
	BackupResticPurgePath                     string            `mapstructure:"backup-restic-purge-path" toml:"backup-restic-purge-path" json:"backupResticPurgePath"`
	BackupResticPurgePrune                    bool              `mapstructure:"backup-restic-purge-prune" toml:"backup-restic-purge-prune" json:"backupResticPurgePrune"`
	BackupResticPurgePruneCompact             bool              `mapstructure:"backup-restic-purge-prune-compact" toml:"backup-restic-purge-prune-compact" json:"backupResticPurgePruneCompact"`
	BackupResticPurgePruneMaxUnused           string            `mapstructure:"backup-restic-purge-prune-max-unused" toml:"backup-restic-purge-prune-max-unused" json:"backupResticPurgePruneMaxUnused"`
	BackupResticPurgePruneMaxRepackSize       string            `mapstructure:"backup-restic-purge-prune-max-repack-size" toml:"backup-restic-purge-prune-max-repack-size" json:"backupResticPurgePruneMaxRepackSize"`
	BackupResticPurgePruneRepackCacheableOnly bool              `mapstructure:"backup-restic-purge-prune-repack-cacheable-only" toml:"backup-restic-purge-prune-repack-cacheable-only" json:"backupResticPurgePruneRepackCacheableOnly"`
	BackupResticPurgePruneRepackSmall         bool              `mapstructure:"backup-restic-purge-prune-repack-small" toml:"backup-restic-purge-prune-repack-small" json:"backupResticPurgePruneRepackSmall"`
	BackupResticPurgePruneRepackUncompressed  bool              `mapstructure:"backup-restic-purge-prune-repack-uncompressed" toml:"backup-restic-purge-prune-repack-uncompressed" json:"backupResticPurgePruneRepackUncompressed"`
	BackupArchiveMode                         string            `mapstructure:"backup-archive-mode" toml:"backup-archive-mode" json:"backupArchiveMode"`
	BackupArchiveName                         string            `mapstructure:"backup-archive-name" toml:"backup-archive-name" json:"backupArchiveName"`
	Archives                                  []ArchiveConfig   `mapstructure:"archive" toml:"archive" json:"archives"`
	S3Providers                               S3ProviderBlocks  `mapstructure:"s3-provider" toml:"-" json:"-"`
	SecretKvs                                 []SecretKvConfig  `mapstructure:"secret-kv" toml:"secret-kv" json:"secretKvs"`
	// ServerSecretKvs are the server level's credential stores (CREDENTIAL_STORES.md "Two
	// levels"): the server secrets only, never copied to a cluster, set by the instance's sysops
	// and extsysops only; never in a cluster's config nor its JSON
	ServerSecretKvs                          []SecretKvConfig `scope:"server" mapstructure:"server-secret-kv" toml:"-" json:"-"`
	SecretKvQueueLimit                       int              `mapstructure:"secret-kv-queue-limit" toml:"secret-kv-queue-limit" json:"secretKvQueueLimit"`
	SecretKvWriteTimeout                     int              `mapstructure:"secret-kv-write-timeout" toml:"secret-kv-write-timeout" json:"secretKvWriteTimeout"`
	SecretKvRetryInterval                    int              `mapstructure:"secret-kv-retry-interval" toml:"secret-kv-retry-interval" json:"secretKvRetryInterval"`
	SecretKvStartTimeout                     int              `mapstructure:"secret-kv-start-timeout" toml:"secret-kv-start-timeout" json:"secretKvStartTimeout"`
	BackupArchiveRemoveOriginal              bool             `mapstructure:"backup-archive-remove-original" toml:"backup-archive-remove-original" json:"backupArchiveRemoveOriginal"`
	BackupDiscovery                          bool             `mapstructure:"backup-discovery" toml:"backup-discovery" json:"backupDiscovery"`
	BackupDiscoveryCandidateMax              int              `mapstructure:"backup-discovery-candidate-max" toml:"backup-discovery-candidate-max" json:"backupDiscoveryCandidateMax"`
	BackupVerification                       bool             `mapstructure:"backup-verification" toml:"backup-verification" json:"backupVerification"`
	BackupVerificationLevel                  string           `mapstructure:"backup-verification-level" toml:"backup-verification-level" json:"backupVerificationLevel"`
	BackupVerificationHost                   string           `mapstructure:"backup-verification-host" toml:"backup-verification-host" json:"backupVerificationHost"`
	BackupVerificationCredential             string           `secret:"true" mapstructure:"backup-verification-credential" toml:"backup-verification-credential" json:"-"`
	BackupVerificationTimeout                int              `mapstructure:"backup-verification-timeout" toml:"backup-verification-timeout" json:"backupVerificationTimeout"`
	BackupVerificationRunHistory             int              `mapstructure:"backup-verification-run-history" toml:"backup-verification-run-history" json:"backupVerificationRunHistory"`
	BackupVerificationRegisteredProven       bool             `mapstructure:"backup-verification-registered-proven" toml:"backup-verification-registered-proven" json:"backupVerificationRegisteredProven"`
	BackupRestic                             bool             `mapstructure:"backup-restic" toml:"backup-restic" json:"backupRestic"`
	BackupResticBinaryPath                   string           `mapstructure:"backup-restic-binary-path" toml:"backup-restic-binary-path" json:"backupResticBinaryPath"`
	BackupResticLocalRepository              string           `mapstructure:"backup-restic-local-repository" toml:"backup-restic-local-repository" json:"backupResticLocalRepository"`
	BackupResticAwsAccessKeyId               string           `mapstructure:"backup-restic-aws-access-key-id" toml:"backup-restic-aws-access-key-id" json:"backupResticAwsAccessKeyId"`
	BackupResticAwsAccessSecret              string           `secret:"true" mapstructure:"backup-restic-aws-access-secret"  toml:"backup-restic-aws-access-secret" json:"-"`
	BackupResticAwsRegion                    string           `mapstructure:"backup-restic-aws-region" toml:"backup-restic-aws-region" json:"backupResticAwsRegion"`
	BackupResticAwsEndpoint                  string           `mapstructure:"backup-restic-aws-endpoint" toml:"backup-restic-aws-endpoint" json:"backupResticAwsEndpoint"`
	BackupResticAwsBucket                    string           `mapstructure:"backup-restic-aws-bucket" toml:"backup-restic-aws-bucket" json:"backupResticAwsBucket"`
	BackupResticAwsPrefix                    string           `mapstructure:"backup-restic-aws-prefix" toml:"backup-restic-aws-prefix" json:"backupResticAwsPrefix"`
	BackupResticRepoAppendCluster            bool             `mapstructure:"backup-restic-repo-append-cluster" toml:"backup-restic-repo-append-cluster" json:"backupResticRepoAppendCluster"`
	BackupResticAdditionalEnv                string           `mapstructure:"backup-restic-additional-env" toml:"backup-restic-additional-env" json:"backupResticAdditionalEnv"`
	BackupResticRepository                   string           `mapstructure:"backup-restic-repository" toml:"backup-restic-repository" json:"backupResticRepository"`
	BackupResticPassword                     string           `secret:"true" mapstructure:"backup-restic-password"  toml:"backup-restic-password" json:"-"`
	BackupResticAws                          bool             `mapstructure:"backup-restic-aws"  toml:"backup-restic-aws" json:"backupResticAws"`
	BackupWriteStallTimeout                  int              `mapstructure:"backup-write-stall-timeout" toml:"backup-write-stall-timeout" json:"backupWriteStallTimeout"`
	BackupWriteStallLeakGrace                int              `mapstructure:"backup-write-stall-leak-grace" toml:"backup-write-stall-leak-grace" json:"backupWriteStallLeakGrace"`
	BackupResticTimeout                      int              `mapstructure:"backup-restic-timeout"  toml:"backup-restic-timeout" json:"backupResticTimeout"`
	BackupResticDumpTimeout                  int              `mapstructure:"backup-restic-dump-timeout" toml:"backup-restic-dump-timeout" json:"backupResticDumpTimeout"`
	BackupResticDirMode                      int              `mapstructure:"backup-restic-dir-mode" toml:"backup-restic-dir-mode" json:"backupResticDirMode"`
	BackupResticFileMode                     int              `mapstructure:"backup-restic-file-mode" toml:"backup-restic-file-mode" json:"backupResticFileMode"`
	BackupResticPurgeOldestOnDiskSpace       bool             `mapstructure:"backup-restic-purge-oldest-on-disk-space" toml:"backup-restic-purge-oldest-on-disk-space" json:"backupResticPurgeOldestOnDiskSpace"`
	BackupResticPurgeOldestOnDiskThreshold   int              `mapstructure:"backup-restic-purge-oldest-on-disk-threshold" toml:"backup-restic-purge-oldest-on-disk-treshold" json:"backupResticPurgeOldestOnDiskTreshold"`
	BackupResticReseedStrategy               string           `mapstructure:"backup-restic-reseed-strategy" toml:"backup-restic-reseed-strategy" json:"backupResticReseedStrategy"`
	BackupResticReseedTempDir                string           `mapstructure:"backup-restic-reseed-temp-dir" toml:"backup-restic-reseed-temp-dir" json:"backupResticReseedTempDir"`
	BackupResticMetadataExtractorConcurrency int              `mapstructure:"backup-restic-metadata-extractor-concurrency" toml:"backup-restic-metadata-extractor-concurrency" json:"backupResticMetadataExtractorConcurrency"`
	// Restic mount settings (used for manual mount operations).
	BackupResticMountTargetDir            string `mapstructure:"backup-restic-mount-target-dir" toml:"backup-restic-mount-target-dir" json:"backupResticMountTargetDir"`
	BackupResticMountHost                 string `mapstructure:"backup-restic-mount-host" toml:"backup-restic-mount-host" json:"backupResticMountHost"`
	BackupResticMountTag                  string `mapstructure:"backup-restic-mount-tag" toml:"backup-restic-mount-tag" json:"backupResticMountTag"`
	BackupResticMountPath                 string `mapstructure:"backup-restic-mount-path" toml:"backup-restic-mount-path" json:"backupResticMountPath"`
	BackupResticMountPathTemplate         string `mapstructure:"backup-restic-mount-path-template" toml:"backup-restic-mount-path-template" json:"backupResticMountPathTemplate"`
	BackupResticMountTimeTemplate         string `mapstructure:"backup-restic-mount-time-template" toml:"backup-restic-mount-time-template" json:"backupResticMountTimeTemplate"`
	BackupResticMountAllowOther           bool   `mapstructure:"backup-restic-mount-allow-other" toml:"backup-restic-mount-allow-other" json:"backupResticMountAllowOther"`
	BackupResticMountNoDefaultPermissions bool   `mapstructure:"backup-restic-mount-no-default-permissions" toml:"backup-restic-mount-no-default-permissions" json:"backupResticMountNoDefaultPermissions"`
	BackupResticMountOwnerRoot            bool   `mapstructure:"backup-restic-mount-owner-root" toml:"backup-restic-mount-owner-root" json:"backupResticMountOwnerRoot"`
	BackupResticMountNoLock               bool   `mapstructure:"backup-restic-mount-no-lock" toml:"backup-restic-mount-no-lock" json:"backupResticMountNoLock"`
	BackupResticMountVerbose              int    `mapstructure:"backup-restic-mount-verbose" toml:"backup-restic-mount-verbose" json:"backupResticMountVerbose"`
	BackupResticMountQuiet                bool   `mapstructure:"backup-restic-mount-quiet" toml:"backup-restic-mount-quiet" json:"backupResticMountQuiet"`
	// BackupResticMountRecoveryEnabled controls cleanup of stale restic mounts on startup.
	BackupResticMountRecoveryEnabled bool `mapstructure:"backup-restic-mount-recovery-enabled" toml:"backup-restic-mount-recovery-enabled" json:"backupResticMountRecoveryEnabled"`
	// BackupResticMountDir defines the base directory for restic FUSE mounts.
	// Default base is <working-dir>/<cluster>/mount. Relative paths resolve under that base.
	BackupResticMountDir           string `scope:"server" mapstructure:"backup-restic-mount-dir" toml:"backup-restic-mount-dir" json:"backupResticMountDir"`
	BackupResticReseedCleanup      bool   `mapstructure:"backup-restic-reseed-cleanup" toml:"backup-restic-reseed-cleanup" json:"backupResticReseedCleanup"`
	BackupResticReseedTimeout      int    `mapstructure:"backup-restic-reseed-timeout" toml:"backup-restic-reseed-timeout" json:"backupResticReseedTimeout"`
	BackupResticAllowUnsafeMount   bool   `mapstructure:"backup-restic-allow-unsafe-mount" toml:"backup-restic-allow-unsafe-mount" json:"backupResticAllowUnsafeMount"`
	BackupResticAutoInit           bool   `mapstructure:"backup-restic-auto-init" toml:"backup-restic-auto-init" json:"backupResticAutoInit"`
	BackupResticS3Mode             string `mapstructure:"backup-restic-s3-mode" toml:"backup-restic-s3-mode" json:"backupResticS3Mode"`
	BackupReconcileInterval        int    `mapstructure:"backup-reconcile-interval" toml:"backup-reconcile-interval" json:"backupReconcileInterval"`
	BackupReconcileAutoCleanup     bool   `mapstructure:"backup-reconcile-auto-cleanup" toml:"backup-reconcile-auto-cleanup" json:"backupReconcileAutoCleanup"`
	BackupStreaming                bool   `mapstructure:"backup-streaming" toml:"backup-streaming" json:"backupStreaming"`
	BackupStreamingDebug           bool   `mapstructure:"backup-streaming-debug" toml:"backup-streaming-debug" json:"backupStreamingDebug"`
	BackupStreamingAwsAccessKeyId  string `mapstructure:"backup-streaming-aws-access-key-id" toml:"backup-streaming-aws-access-key-id" json:"-"`
	BackupStreamingAwsAccessSecret string `secret:"true" mapstructure:"backup-streaming-aws-access-secret"  toml:"backup-streaming-aws-access-secret" json:"-"`
	BackupStreamingEndpoint        string `mapstructure:"backup-streaming-endpoint" toml:"backup-streaming-endpoint" json:"backupStreamingEndpoint"`
	BackupStreamingRegion          string `mapstructure:"backup-streaming-region" toml:"backup-streaming-region" json:"backupStreamingRegion"`
	BackupStreamingBucket          string `mapstructure:"backup-streaming-bucket" toml:"backup-streaming-bucket" json:"backupStreamingBucket"`
	BackupStreamingProvider        string `mapstructure:"backup-streaming-provider" toml:"backup-streaming-provider" json:"backupStreamingProvider"`
	BackupMysqldumpPath            string `mapstructure:"backup-mysqldump-path" toml:"backup-mysqldump-path" json:"backupMysqldumpPath"`
	BackupMysqldumpOptions         string `mapstructure:"backup-mysqldump-options" toml:"backup-mysqldump-options" json:"backupMysqldumpOptions"`
	BackupMyDumperPath             string `mapstructure:"backup-mydumper-path" toml:"backup-mydumper-path" json:"backupMydumperPath"`
	BackupMyLoaderPath             string `mapstructure:"backup-myloader-path" toml:"backup-myloader-path" json:"backupMyloaderPath"`
	BackupMyLoaderOptions          string `mapstructure:"backup-myloader-options" toml:"backup-myloader-options" json:"backupMyLoaderOptions"`
	BackupMyDumperOptions          string `mapstructure:"backup-mydumper-options" toml:"backup-mydumper-options" json:"backupMyDumperOptions"`
	BackupMyDumperRegex            string `mapstructure:"backup-mydumper-regex" toml:"backup-mydumper-regex" json:"backupMyDumperRegex"`
	BackupMyDumperStream           bool   `mapstructure:"backup-mydumper-stream" toml:"backup-mydumper-stream" json:"backupMyDumperStream"`
	BackupMyDumperStreamFormat     string `mapstructure:"backup-mydumper-stream-format" toml:"backup-mydumper-stream-format" json:"backupMyDumperStreamFormat"`
	BackupMyDumperStreamFile       string `mapstructure:"backup-mydumper-stream-file" toml:"backup-mydumper-stream-file" json:"backupMyDumperStreamFile"`
	BackupMysqlbinlogPath          string `mapstructure:"backup-mysqlbinlog-path" toml:"backup-mysqlbinlog-path" json:"backupMysqlbinlogPath"`
	BackupMysqlclientPath          string `mapstructure:"backup-mysqlclient-path" toml:"backup-mysqlclient-path" json:"backupMysqlclientPath"`
	BackupMysqlclientOptions       string `mapstructure:"backup-mysqlclient-options" toml:"backup-mysqlclient-options" json:"backupMysqlclientOptions"`
	BackupMysqldumpSplitDump       bool   `mapstructure:"backup-mysqldump-splitdump" toml:"backup-mysqldump-splitdump" json:"backupMysqldumpSplitDump"`
	BackupSplitdumpCreateDatabases bool   `mapstructure:"backup-splitdump-create-databases" toml:"backup-splitdump-create-databases" json:"backupSplitdumpCreateDatabases"`
	BackupMytopPath                string `mapstructure:"backup-mytop-path" toml:"backup-mytop-path" json:"backupMytopPath"`
	BackupGottyClientPath          string `mapstructure:"backup-gotty-client-path" toml:"backup-gotty-client-path" json:"backupGottyClientPath"`
	TtyShareBinaryPath             string `mapstructure:"tty-share-binary-path" toml:"tty-share-binary-path" json:"ttyShareBinaryPath"`
	ReplicationManagerCliPath      string `mapstructure:"replication-manager-cli-path" toml:"replication-manager-cli-path" json:"replicationManagerCliPath"`
	BackupBinlogs                  bool   `mapstructure:"backup-binlogs" toml:"backup-binlogs" json:"backupBinlogs"`
	BackupBinlogsKeep              int    `mapstructure:"backup-binlogs-keep" toml:"backup-binlogs-keep" json:"backupBinlogsKeep"`
	BackupLockDDL                  bool   `mapstructure:"backup-lockddl" toml:"backup-lockddl" json:"backupLockDDL"`
	BackupRestoreVersionStrict     bool   `mapstructure:"backup-restore-version-strict" toml:"backup-restore-version-strict" json:"backupRestoreVersionStrict"`
	BackupRestoreDefinerStrict     bool   `mapstructure:"backup-restore-definer-strict" toml:"backup-restore-definer-strict" json:"backupRestoreDefinerStrict"`
	BinlogCopyMode                 string `mapstructure:"binlog-copy-mode" toml:"binlog-copy-mode" json:"binlogCopyMode"`
	BinlogCopyScript               string `mapstructure:"binlog-copy-script" toml:"binlog-copy-script" json:"binlogCopyScript"`
	BinlogRotationScript           string `mapstructure:"binlog-rotation-script" toml:"binlog-rotation-script" json:"binlogRotationScript"`
	BinlogParseMode                string `mapstructure:"binlog-parse-mode" toml:"binlog-parse-mode" json:"binlogParseMode"`
	ClusterConfigPath              string `mapstructure:"cluster-config-file" toml:"-" json:"-"`
	VaultServerAddr                string `mapstructure:"vault-server-addr" toml:"vault-server-addr" json:"vaultServerAddr"`
	VaultRoleId                    string `mapstructure:"vault-role-id" toml:"vault-role-id" json:"vaultRoleId"`
	VaultSecretId                  string `secret:"true" mapstructure:"vault-secret-id" toml:"vault-secret-id" json:"vaultSecretId"`
	VaultMode                      string `mapstructure:"vault-mode" toml:"vault-mode" json:"vaultMode"`
	VaultMount                     string `mapstructure:"vault-mount" toml:"vault-mount" json:"vaultMount"`
	VaultAuth                      string `mapstructure:"vault-auth" toml:"vault-auth" json:"vaultAuth"`
	VaultToken                     string `secret:"true" mapstructure:"vault-token" toml:"vault-token" json:"vaultToken"`
	LogVault                       bool   `mapstructure:"log-vault" toml:"log-vault" json:"logVault"`
	LogVaultLevel                  int    `mapstructure:"log-level-vault" toml:"log-level-vault" json:"logVaultLevel"`
	GitUrl                         string `scope:"server" mapstructure:"git-url" toml:"git-url" json:"gitUrl"`
	GitUrlPull                     string `scope:"server" mapstructure:"git-url-pull" toml:"git-url-pull" json:"gitUrlPull"`
	GitUsername                    string `scope:"server" mapstructure:"git-username" toml:"git-username" json:"gitUsername"`
	GitAccesToken                  string `secret:"true" scope:"server" mapstructure:"git-acces-token" toml:"git-acces-token" json:"-"`
	GitPullAccesToken              string `secret:"true" scope:"server" mapstructure:"git-pull-access-token" toml:"git-pull-access-token" json:"-"`
	Cloud18GitProjectID            int    `scope:"server" mapstructure:"cloud18-git-project-id" toml:"cloud18-git-project-id" json:"cloud18GitProjectId"`
	Cloud18GitPullProjectID        int    `scope:"server" mapstructure:"cloud18-git-pull-project-id" toml:"cloud18-git-pull-project-id" json:"cloud18GitPullProjectId"`
	Cloud18GitTokenExpires         string `scope:"server" mapstructure:"cloud18-git-token-expires" toml:"cloud18-git-token-expires" json:"cloud18GitTokenExpires"`
	Cloud18Unregister              bool   `scope:"server" mapstructure:"cloud18-unregister" toml:"cloud18-unregister" json:"cloud18Unregister"`
	GitMonitoringTicker            int    `scope:"server" mapstructure:"git-monitoring-ticker" toml:"git-monitoring-ticker" json:"gitMonitoringTicker"`
	GitConfigSyncStandby           bool   `mapstructure:"git-config-sync-standby" toml:"git-config-sync-standby" json:"gitConfigSyncStandby"`
	Cloud18                        bool   `scope:"server" mapstructure:"cloud18"  toml:"cloud18" json:"cloud18"`
	Cloud18Domain                  string `scope:"server" mapstructure:"cloud18-domain" toml:"cloud18-domain" json:"cloud18Domain" groups:"apps"`
	Cloud18SubDomain               string `scope:"server" mapstructure:"cloud18-sub-domain" toml:"cloud18-sub-domain" json:"cloud18SubDomain" groups:"apps"`
	Cloud18SubDomainZone           string `scope:"server" mapstructure:"cloud18-sub-domain-zone" toml:"cloud18-sub-domain-zone" json:"cloud18SubDomainZone" groups:"apps"`

	Cloud18GitUser                   string  `scope:"server" mapstructure:"cloud18-gitlab-user" toml:"cloud18-gitlab-user" json:"cloud18GitUser"`
	Cloud18GitPassword               string  `secret:"true" scope:"server" mapstructure:"cloud18-gitlab-password" toml:"cloud18-gitlab-password" json:"-"`
	Cloud18IdentityURL               string  `scope:"server" mapstructure:"cloud18-identity-url" toml:"cloud18-identity-url" json:"cloud18IdentityUrl"`
	Cloud18SSOLogin                  bool    `scope:"server" mapstructure:"cloud18-sso-login" toml:"cloud18-sso-login" json:"cloud18SsoLogin"`
	Cloud18LoginResume               bool    `scope:"server" mapstructure:"cloud18-login-resume" toml:"cloud18-login-resume" json:"cloud18LoginResume"`
	Cloud18AutoReregister            bool    `scope:"server" mapstructure:"cloud18-auto-reregister" toml:"cloud18-auto-reregister" json:"cloud18AutoReregister"`
	Cloud18LoginACR                  string  `scope:"server" mapstructure:"cloud18-login-acr" toml:"cloud18-login-acr" json:"cloud18LoginAcr"`
	Cloud18LoginIdp                  string  `scope:"server" mapstructure:"cloud18-login-idp" toml:"cloud18-login-idp" json:"cloud18LoginIdp"`
	Cloud18LoginIdpLabel             string  `scope:"server" mapstructure:"cloud18-login-idp-label" toml:"cloud18-login-idp-label" json:"cloud18LoginIdpLabel"`
	Cloud18GatewayDomainName         string  `scope:"server" mapstructure:"cloud18-gateway-domain-name" toml:"cloud18-gateway-domain-name"  json:"cloud18GatewayDomainName"`
	Cloud18GatewayService            string  `scope:"server" mapstructure:"cloud18-gateway-service" toml:"Cloud18-gateway-service" json:"cloud18GatewayService"`
	Cloud18CrmApiUrl                 string  `scope:"server" mapstructure:"cloud18-crm-api-url" toml:"cloud18-crm-api-url" json:"cloud18CrmApiUrl"`
	Cloud18DomainAddScript           string  `scope:"server" mapstructure:"cloud18-domain-add-script" toml:"cloud18-domain-add-script" json:"cloud18DomainAddScript"`
	Cloud18DomainDropScript          string  `scope:"server" mapstructure:"cloud18-domain-drop-script" toml:"cloud18-domain-drop-script" json:"cloud18DomainDropScript"`
	Cloud18DomainUser                string  `scope:"server" mapstructure:"cloud18-domain-user" toml:"cloud18-domain-user" json:"cloud18DomainUser"`
	Cloud18DomainSecret              string  `secret:"true" scope:"server" mapstructure:"cloud18-domain-secret" toml:"cloud18-domain-secret" json:"cloud18DomainSecret"`
	Cloud18Shared                    bool    `mapstructure:"cloud18-shared"  toml:"cloud18-shared" json:"cloud18Shared"`
	Cloud18PlatformDescription       string  `mapstructure:"cloud18-platform-description"  toml:"cloud18-platform-description" json:"cloud18PlatformDescription"`
	Cloud18MonthlyInfraCost          float64 `mapstructure:"cloud18-monthly-infra-cost"  toml:"cloud18-monthly-infra-cost" json:"cloud18MonthlyInfraCost"`
	Cloud18MonthlyLicenseCost        float64 `mapstructure:"cloud18-monthly-license-cost"  toml:"cloud18-monthly-license-cost" json:"cloud18MonthlyLicenseCost"`
	Cloud18MonthlySysopsCost         float64 `mapstructure:"cloud18-monthly-sysops-cost"  toml:"cloud18-monthly-sysops-cost" json:"cloud18MonthlySysopsCost"`
	Cloud18MonthlyDbopsCost          float64 `mapstructure:"cloud18-monthly-dbops-cost"  toml:"cloud18-monthly-dbops-cost" json:"cloud18MonthlyDbopsCost"`
	Cloud18MonthlyExternalSysopsCost float64 `mapstructure:"cloud18-monthly-external-sysops-cost" toml:"cloud18-monthly-external-sysops-cost" json:"cloud18MonthlyExternalSysopsCost"`
	Cloud18MonthlyExternalDbopsCost  float64 `mapstructure:"cloud18-monthly-external-dbops-cost" toml:"cloud18-monthly-external-dbops-cost" json:"cloud18MonthlyExternalDbopsCost"`
	Cloud18PromotionPct              float64 `mapstructure:"cloud18-promotion-pct"  toml:"cloud18-promotion-pct" json:"cloud18PromotionPct"`
	Cloud18SlaResponseTime           float64 `mapstructure:"cloud18-sla-response-time"  toml:"cloud18-sla-response-time" json:"cloud18SlaResponseTime"`
	Cloud18SlaRepairTime             float64 `mapstructure:"cloud18-sla-repair-time"  toml:"cloud18-sla-repair-time" json:"cloud18SlaRepairTime"`
	Cloud18SlaProvisionTime          float64 `mapstructure:"cloud18-sla-provision-time"  toml:"cloud18-sla-provision-time" json:"cloud18SlaProvisionTime"`
	Cloud18CostCurrency              string  `mapstructure:"cloud18-cost-currency"  toml:"cloud18-cost-currency" json:"cloud18CostCurrency"`
	Cloud18InfraCPUModel             string  `mapstructure:"cloud18-infra-cpu-model"  toml:"cloud18-infra-cpu-model" json:"cloud18InfraCpuModel"`
	Cloud18InfraCPUFreq              string  `mapstructure:"cloud18-infra-cpu-freq"  toml:"cloud18-infra-cpu-freq" json:"cloud18InfraCpuFreq"`
	Cloud18InfraDescription          string  `mapstructure:"cloud18-infra-description"  toml:"cloud18-infra-description" json:"cloud18InfraDescription"`
	Cloud18InfraDataCenters          string  `mapstructure:"cloud18-infra-data-centers"  toml:"cloud18-infra-data-centers" json:"cloud18InfraDataCenters"`
	Cloud18InfraPublicBandwidth      float64 `mapstructure:"cloud18-infra-public-bandwidth"  toml:"cloud18-infra-public-bandwidth" json:"cloud18InfraPublicBandwidth"`
	Cloud18InfraGeoLocalizations     string  `mapstructure:"cloud18-infra-geo-localizations"  toml:"cloud18-infra-geo-localizations" json:"cloud18InfraGeoLocalizations"`
	Cloud18DbOps                     string  `mapstructure:"cloud18-dbops"  toml:"cloud18-dbops" json:"cloud18DbOps"`
	Cloud18ExternalDbOps             string  `mapstructure:"cloud18-external-dbops"  toml:"cloud18-external-dbops" json:"cloud18ExternalDbOps"`
	Cloud18ExternalDbOpsStatus       string  `mapstructure:"cloud18-external-dbops-status"  toml:"cloud18-external-dbops-status" json:"cloud18ExternalDbOpsStatus"`
	Cloud18ExternalSysOps            string  `mapstructure:"cloud18-external-sysops" toml:"cloud18-external-sysops" json:"cloud18ExternalSysOps"`
	Cloud18ExternalSysOpsStatus      string  `mapstructure:"cloud18-external-sysops-status" toml:"cloud18-external-sysops-status" json:"cloud18ExternalSysOpsStatus"`
	Cloud18InfraCertifications       string  `mapstructure:"cloud18-infra-certifications"  toml:"cloud18-infra-certifications" json:"cloud18InfraCertifications"`
	Cloud18OpenDbops                 bool    `mapstructure:"cloud18-open-dbops"  toml:"cloud18-open-dbops" json:"cloud18OpenDbops"`
	Cloud18SubscribedDbops           bool    `mapstructure:"cloud18-subscribed-dbops"  toml:"cloud18-subscribed-dbops" json:"cloud18SubscribedDbops"`
	Cloud18SubscriptionPlan          string  `scope:"server" mapstructure:"cloud18-subscription-plan" toml:"cloud18-subscription-plan" json:"cloud18SubscriptionPlan"`
	// Cloud18LicenseFile, when set, is the single switch for offline-license mode:
	// the instance sources its plan from this signed file instead of the CRM (for
	// air-gapped/PCI instances). Empty = normal online CRM path.
	Cloud18LicenseFile                          string  `scope:"server" mapstructure:"cloud18-license-file" toml:"cloud18-license-file" json:"cloud18LicenseFile"`
	Cloud18PeerHealthMode                       string  `scope:"server" mapstructure:"cloud18-peer-health-mode" toml:"cloud18-peer-health-mode" json:"cloud18PeerHealthMode"`
	Cloud18DisablePeers                         bool    `scope:"server" mapstructure:"cloud18-disable-peers" toml:"cloud18-disable-peers" json:"cloud18DisablePeers"`
	Cloud18SelfServiceClusters                  bool    `scope:"server" mapstructure:"cloud18-self-service-clusters" toml:"cloud18-self-service-clusters" json:"cloud18SelfServiceClusters"`
	Cloud18SelfServiceMaxClustersPerUser        int     `scope:"server" mapstructure:"cloud18-self-service-max-clusters-per-user" toml:"cloud18-self-service-max-clusters-per-user" json:"cloud18SelfServiceMaxClustersPerUser"`
	Cloud18SelfServiceCacheSeconds              int     `scope:"server" mapstructure:"cloud18-self-service-cache-seconds" toml:"cloud18-self-service-cache-seconds" json:"cloud18SelfServiceCacheSeconds"`
	Cloud18SelfServiceClustersEnabledScript     string  `scope:"server" mapstructure:"cloud18-self-service-clusters-enabled-script" toml:"cloud18-self-service-clusters-enabled-script" json:"cloud18SelfServiceClustersEnabledScript"`
	Cloud18SelfServiceClustersCanBorrow         bool    `scope:"server" mapstructure:"cloud18-self-service-clusters-can-borrow" toml:"cloud18-self-service-clusters-can-borrow" json:"cloud18SelfServiceClustersCanBorrow"`
	Cloud18SelfServiceClustersCanConsumeForSale bool    `scope:"server" mapstructure:"cloud18-self-service-clusters-can-consume-for-sale" toml:"cloud18-self-service-clusters-can-consume-for-sale" json:"cloud18SelfServiceClustersCanConsumeForSale"`
	Cloud18DisableForSale                       bool    `scope:"server" mapstructure:"cloud18-disable-for-sale" toml:"cloud18-disable-for-sale" json:"cloud18DisableForSale"`
	Cloud18MarketplacePricingMode               string  `scope:"server" mapstructure:"cloud18-marketplace-pricing-mode" toml:"cloud18-marketplace-pricing-mode" json:"cloud18MarketplacePricingMode"`
	Cloud18MarketplaceDBUPrice                  float64 `scope:"server" mapstructure:"cloud18-marketplace-dbu-price" toml:"cloud18-marketplace-dbu-price" json:"cloud18MarketplaceDbuPrice"`
	Cloud18MarketplaceAPUPrice                  float64 `scope:"server" mapstructure:"cloud18-marketplace-apu-price" toml:"cloud18-marketplace-apu-price" json:"cloud18MarketplaceApuPrice"`
	Cloud18MarketplaceBKUPrice                  float64 `scope:"server" mapstructure:"cloud18-marketplace-bku-price" toml:"cloud18-marketplace-bku-price" json:"cloud18MarketplaceBkuPrice"`
	Cloud18MarketplaceBAUPrice                  float64 `scope:"server" mapstructure:"cloud18-marketplace-bau-price" toml:"cloud18-marketplace-bau-price" json:"cloud18MarketplaceBauPrice"`
	// Cloud18HiddenPartners: the partners (their cloud18-domain, comma-separated) whose clusters a
	// partner-plan instance does not show nor quote; empty shows every partner. Cloud18HideNewPartners
	// adds each partner that appears in the catalogue to it; Cloud18KnownPartners is the partners
	// the instance has already seen, kept so a restart never hides again one the admin showed.
	Cloud18HiddenPartners  string `scope:"server" mapstructure:"cloud18-hidden-partners" toml:"cloud18-hidden-partners" json:"cloud18HiddenPartners"`
	Cloud18HideNewPartners bool   `scope:"server" mapstructure:"cloud18-hide-new-partners" toml:"cloud18-hide-new-partners" json:"cloud18HideNewPartners"`
	Cloud18KnownPartners   string `scope:"server" mapstructure:"cloud18-known-partners" toml:"cloud18-known-partners" json:"cloud18KnownPartners"`
	// GWU (#1872): the gateway network unit, egress through the Cloud18 gateways.
	// Cloud18GatewayBandwidthMbit: the shared uplink of each gateway in Mb/s, a list aligned with
	// cloud18-gateway-service; the bandwidth is tracked per cluster against it, not invoiced (#1872).
	Cloud18GatewayBandwidthMbit string `scope:"server" mapstructure:"cloud18-gateway-bandwidth-mbit" toml:"cloud18-gateway-bandwidth-mbit" json:"cloud18GatewayBandwidthMbit"`
	// GWU for the BO (#1872): the first cloud18-marketplace-gwu-free-units GWU of BANDWIDTH (10 = 1 Gb/s) are free
	// for every cluster; bandwidth held above them is reported on top (only possible where the gateways give more).
	Cloud18MarketplaceGWUFreeUnits         int                    `mapstructure:"cloud18-marketplace-gwu-free-units" toml:"cloud18-marketplace-gwu-free-units" json:"cloud18MarketplaceGwuFreeUnits"`
	Cloud18MarketplaceGWUPrice             float64                `scope:"server" mapstructure:"cloud18-marketplace-gwu-price" toml:"cloud18-marketplace-gwu-price" json:"cloud18MarketplaceGwuPrice"`
	Cloud18MarketplaceGWUUnitMbit          float64                `scope:"server" mapstructure:"cloud18-marketplace-gwu-unit-mbit" toml:"cloud18-marketplace-gwu-unit-mbit" json:"cloud18MarketplaceGwuUnitMbit"`
	Cloud18MarketplaceBAUClientStorage     bool                   `mapstructure:"cloud18-marketplace-bau-client-storage" toml:"cloud18-marketplace-bau-client-storage" json:"cloud18MarketplaceBauClientStorage"`
	Cloud18MarketplaceOvercommitPricePct   int                    `scope:"server" mapstructure:"cloud18-marketplace-overcommit-price-pct" toml:"cloud18-marketplace-overcommit-price-pct" json:"cloud18MarketplaceOvercommitPricePct"`
	Cloud18MarketplaceUndercommitPricePct  int                    `scope:"server" mapstructure:"cloud18-marketplace-undercommit-price-pct" toml:"cloud18-marketplace-undercommit-price-pct" json:"cloud18MarketplaceUndercommitPricePct"`
	Cloud18OpenSysops                      bool                   `mapstructure:"cloud18-open-sysops"  toml:"cloud18-open-sysops" json:"cloud18OpenSysops"`
	Cloud18DatabaseReadWriteSplitSrvRecord string                 `mapstructure:"cloud18-database-read-write-split-srv-record"  toml:"cloud18-database-read-write-split-srv-record" json:"cloud18DatabaseReadWriteSplitSrvRecord"`
	Cloud18DatabaseReadSrvRecord           string                 `mapstructure:"cloud18-database-read-srv-record"  toml:"cloud18-database-read-srv-record" json:"cloud18DatabaseReadSrvRecord"`
	Cloud18DatabaseReadWriteSrvRecord      string                 `mapstructure:"cloud18-database-read-write-srv-record"  toml:"cloud18-database-read-write-srv-record" json:"cloud18DatabaseReadWriteSrvRecord"`
	Cloud18DbaUserCredentials              string                 `secret:"true" mapstructure:"cloud18-dba-user-credentials"  toml:"cloud18-dba-user-credentials" json:"cloud18DbaUserCredential"`
	Cloud18SponsorUserCredentials          string                 `secret:"true" mapstructure:"cloud18-sponsor-user-credentials"  toml:"cloud18-sponsor-user-credentials" json:"cloud18SponsorUserCredential"`
	Cloud18SalesSubscriptionScript         string                 `mapstructure:"cloud18-sales-subscription-script"  toml:"cloud18-sales-subscription-script" json:"cloud18SalesSubscriptionScript"`
	Cloud18SalesSubscriptionValidateScript string                 `mapstructure:"cloud18-sales-subscription-validate-script"  toml:"cloud18-sales-subscription-validate-script" json:"cloud18SalesSubscriptionValidateScript"`
	Cloud18SalesUnsubscribeScript          string                 `mapstructure:"cloud18-sales-unsubscribe-script"  toml:"cloud18-sales-unsubscribe-script" json:"cloud18SalesUnsubscribeScript"`
	Cloud18SalesExternalOpsValidateScript  string                 `mapstructure:"cloud18-sales-external-ops-validate-script"  toml:"cloud18-sales-external-ops-validate-script" json:"cloud18SalesExternalOpsValidateScript"`
	Cloud18SalesExternalOpsStopScript      string                 `mapstructure:"cloud18-sales-external-ops-stop-script"  toml:"cloud18-sales-external-ops-stop-script" json:"cloud18SalesExternalOpsStopScript"`
	Cloud18Alert                           bool                   `mapstructure:"cloud18-alert"  toml:"cloud18-alert" json:"cloud18Alert"`
	Cloud18AlertSlackChannel               string                 `mapstructure:"cloud18-alert-slack-channel"  toml:"cloud18-alert-slack-channel" json:"cloud18AlertSlackChannel"`
	Cloud18AlertSlackURL                   string                 `mapstructure:"cloud18-alert-slack-url"  toml:"cloud18-alert-slack-url" json:"cloud18AlertSlackUrl"`
	Cloud18AlertSlackUser                  string                 `mapstructure:"cloud18-alert-slack-user"  toml:"cloud18-alert-slack-user" json:"cloud18AlertSlackUser"`
	Cloud18HealthRefreshInterval           int                    `mapstructure:"cloud18-health-refresh-interval"  toml:"cloud18-health-refresh-interval" json:"cloud18HealthRefreshInterval"`
	ProvRegister                           bool                   `mapstructure:"opensvc-register" toml:"opensvc-register" json:"opensvcRegister"`
	ProvAdminUser                          string                 `mapstructure:"opensvc-admin-user" toml:"opensvc-admin-user" json:"opensvcAdminUser"`
	Measurement                            bool                   `mapstructure:"measurement" toml:"measurement" json:"measurement"`
	MeasurementAutoClampLimit              bool                   `mapstructure:"measurement-auto-clamp-limit"  toml:"measurement-auto-clamp-limit" json:"measurementAutoClampLimit"`
	LogSecrets                             bool                   `mapstructure:"log-secrets"  toml:"log-secrets" json:"-"`
	Apps                                   []*AppConfig           `mapstructure:"apps" toml:"apps" json:"apps" groups:"apps"`
	Secrets                                *SecretMap             `toml:"-" json:"-"` // locked (#2039)
	SecretKey                              []byte                 `toml:"-" json:"-"`
	ImmuableFlagMap                        map[string]interface{} `toml:"-" json:"-"`
	DynamicFlagMap                         map[string]interface{} `toml:"-" json:"-"`
	DefaultFlagMap                         map[string]interface{} `toml:"-" json:"-"`
	OAuthProvider                          string                 `mapstructure:"api-oauth-provider-url" toml:"api-oauth-provider-url" json:"apiOAuthProvider"`
	OAuthClientID                          string                 `mapstructure:"api-oauth-client-id" toml:"api-oauth-client-id" json:"apiOAuthClientID"`
	OAuthClientSecret                      string                 `secret:"true" mapstructure:"api-oauth-client-secret" toml:"api-oauth-client-secret" json:"apiOAuthClientSecret"`
	CacheStaticMaxAge                      int                    `mapstructure:"cache-static-max-age" toml:"cache-static-max-age" json:"-"`
	TokenTimeout                           int                    `scope:"server" mapstructure:"api-token-timeout" toml:"api-token-timeout" json:"apiTokenTimeout"`
	APISecretLoginTokenTimeout             int                    `scope:"server" mapstructure:"api-secret-login-token-timeout" toml:"api-secret-login-token-timeout" json:"apiSecretLoginTokenTimeout"`
	APISecretLoginWindow                   int                    `scope:"server" mapstructure:"api-secret-login-window" toml:"api-secret-login-window" json:"apiSecretLoginWindow"`
	APISecretReveal                        bool                   `scope:"server" mapstructure:"api-secret-reveal" toml:"api-secret-reveal" json:"apiSecretReveal"`
	APISecretRevealExpireHours             int                    `scope:"server" mapstructure:"api-secret-reveal-expire-hours" toml:"api-secret-reveal-expire-hours" json:"apiSecretRevealExpireHours"`
	APISecretRevealAdminLogin              bool                   `scope:"server" mapstructure:"api-secret-reveal-admin-login" toml:"api-secret-reveal-admin-login" json:"apiSecretRevealAdminLogin"`
	APISecretRevealAdminLoginExpireMinutes int                    `scope:"server" mapstructure:"api-secret-reveal-admin-login-expire-minutes" toml:"api-secret-reveal-admin-login-expire-minutes" json:"apiSecretRevealAdminLoginExpireMinutes"`
	APISecretRevealAdminLoginMaxPerHour    int                    `scope:"server" mapstructure:"api-secret-reveal-admin-login-max-per-hour" toml:"api-secret-reveal-admin-login-max-per-hour" json:"apiSecretRevealAdminLoginMaxPerHour"`
	JobLogBatchSize                        int                    `mapstructure:"job-log-batch-size" toml:"job-log-batch-size" json:"jobLogBatchSize"`
	APIUserTokens                          bool                   `scope:"server" mapstructure:"api-user-tokens" toml:"api-user-tokens" json:"apiUserTokens"`
	APIUserTokensDefaultExpireDays         int                    `scope:"server" mapstructure:"api-user-tokens-default-expire-days" toml:"api-user-tokens-default-expire-days" json:"apiUserTokensDefaultExpireDays"`
	AppAPITokenExpireDays                  int                    `scope:"server" mapstructure:"app-api-token-expire-days" toml:"app-api-token-expire-days" json:"appApiTokenExpireDays"`
	ApiSwaggerEnabled                      bool                   `scope:"server" mapstructure:"api-swagger-enabled" toml:"api-swagger-enabled" json:"apiSwaggerEnabled"`
	TerminalSessionEnabled                 bool                   `scope:"server" mapstructure:"terminal-session-enabled" toml:"terminal-session-enabled" json:"terminalSessionEnabled"`
	TerminalSessionResume                  bool                   `scope:"server" mapstructure:"terminal-session-resume" toml:"terminal-session-resume" json:"terminalSessionResume"`
	TerminalSessionManager                 string                 `mapstructure:"terminal-session-manager" toml:"terminal-session-manager" json:"terminalSessionManager"`
	TerminalSessionAuth                    string                 `scope:"server" mapstructure:"terminal-session-auth" toml:"terminal-session-auth" json:"terminalSessionAuth"`
	// Cloud18ArchiveOfferRequests: the archive offers of the marketplace catalogue whose access
	// the cluster asks the back-office for (comma-separated offer names); the BO harvests it and
	// delivers, in the cluster's inject.toml, the S3 provider (OVH S3) or the archive (a PBS token)
	Cloud18ArchiveOfferRequests string `mapstructure:"cloud18-archive-offer-requests" toml:"cloud18-archive-offer-requests" json:"cloud18ArchiveOfferRequests"`
	//OAuthRedirectURL                          string                 `mapstructure:"api-oauth-redirect-url" toml:"git-url" json:"-"`
	//	BackupResticStoragePolicy                  string `mapstructure:"backup-restic-storage-policy"  toml:"backup-restic-storage-policy" json:"backupResticStoragePolicy"`
	//ProvMode                           string `mapstructure:"prov-mode" toml:"prov-mode" json:"provMode"` //InitContainer vs API

	// SnapshotPluginEntries: the settings of the external snapshot plugins (#2456)
	SnapshotPluginEntries []SnapshotPluginEntry `mapstructure:"snapshot-plugin" toml:"snapshot-plugin" json:"snapshotPlugins"`
	// ReplPluginEntries: the settings of the external replication plugins, declared by their
	// manifests (REPLICATION_INTERFACE.md "Settings: per plugin")
	ReplPluginEntries []ReplPluginEntry `mapstructure:"repl-plugin" toml:"repl-plugin" json:"replPlugins"`

	// AutorejoinAsyncFlashbackDropBinlogMaxTransactions: the cap of the binlog drop of the flashback
	// rejoin (cluster/srv_rejoin_flashback_drop.go), 0 = 10000
	AutorejoinAsyncFlashbackDropBinlogMaxTransactions int `mapstructure:"autorejoin-async-flashback-drop-binlog-max-transactions" toml:"autorejoin-async-flashback-drop-binlog-max-transactions" json:"autorejoinAsyncFlashbackDropBinlogMaxTransactions"`
}

func init() {
	viper.SetDefault("backup-restic-purge-host", "")
	viper.SetDefault("backup-restic-purge-tag", "")
	viper.SetDefault("backup-restic-purge-path", "")
	viper.SetDefault("backup-restic-purge-prune", true)
	viper.SetDefault("backup-restic-purge-prune-compact", false)
	viper.SetDefault("backup-restic-purge-prune-max-unused", "")
	viper.SetDefault("backup-restic-purge-prune-max-repack-size", "")
	viper.SetDefault("backup-restic-purge-prune-repack-cacheable-only", false)
	viper.SetDefault("backup-restic-purge-prune-repack-small", false)
	viper.SetDefault("backup-restic-purge-prune-repack-uncompressed", false)
	viper.SetDefault("backup-restic-repo-append-cluster", true)
}

type AppConfig struct {
	ProvAppType           string `mapstructure:"prov-app-service-type" toml:"prov-app-service-type" json:"provAppServiceType"`
	ProvAppMem            string `measurement:"M,bytes,required" mapstructure:"prov-app-memory" toml:"prov-app-memory" json:"provAppMemory"`
	ProvAppCpuCores       string `mapstructure:"prov-app-cpu-cores" toml:"prov-app-cpu-cores" json:"provAppCpuCores"`
	ProvAppDisk           string `measurement:"G,bytes,required" mapstructure:"prov-app-disk-size" toml:"prov-app-disk-size" json:"provAppDiskSize"`
	ProvAppDiskIops       string `mapstructure:"prov-app-disk-iops" toml:"prov-app-disk-iops" json:"provAppDiskIops"`
	ProvAppDiskType       string `mapstructure:"prov-app-disk-type" toml:"prov-app-disk-type" json:"provAppDiskType"`
	ProvAppDockerImg      string `mapstructure:"prov-app-docker-img" toml:"prov-app-docker-img" json:"provAppDockerImg"`
	ProvAppDockerCmd      string `mapstructure:"prov-app-docker-cmd" toml:"prov-app-docker-cmd" json:"provAppDockerCmd"`
	ProvAppStartTimeout   string `mapstructure:"prov-app-start-timeout" toml:"prov-app-start-timeout" json:"provAppStartTimeout"` // om3 start_timeout and pull_timeout of the app container (10m, 1h); empty = the cluster default
	ProvAppRouteAddr      string `mapstructure:"prov-app-route-addr" toml:"prov-app-route-addr" json:"provAppRouteAddr"`
	ProvAppRoutePort      string `mapstructure:"prov-app-route-port" toml:"prov-app-route-port" json:"provAppRoutePort"`
	ProvAppRouteMask      string `mapstructure:"prov-app-route-mask" toml:"prov-app-route-mask" json:"provAppRouteMask"`
	ProvAppTemplate       string `mapstructure:"prov-app-template" toml:"prov-app-template" json:"provAppTemplate"`
	ProvAppAgents         string `mapstructure:"prov-app-agents" toml:"prov-app-agents" json:"provAppAgents"`
	ProvAppHATopology     string `mapstructure:"prov-app-ha-topology" toml:"prov-app-ha-topology" json:"provAppHaTopology"`
	ProvAppAgentsFailover string `mapstructure:"prov-app-agents-failover" toml:"prov-app-agents-failover" json:"provAppAgentsFailover"`
	ProvAppSizingMode     string `mapstructure:"prov-app-sizing-mode" toml:"prov-app-sizing-mode" json:"provAppSizingMode"`
	ProvAppConfigurator   string `mapstructure:"prov-app-configurator" toml:"prov-app-configurator,omitempty" json:"-"`                               // load-only: the engine named before the configurator types, migrated to app-monitor-mode on load and cleared (cluster.migrateAppConfigurator), never written back
	AppRandomPassword     string `secret:"true" mapstructure:"app-random-password" toml:"app-random-password" json:"appRandomPassword" groups:"apps"` // generated when the template references {{app.randompassword}}, stored encrypted
	AppAPIToken           string `secret:"true" mapstructure:"app-api-token" toml:"app-api-token" json:"appApiToken"`                                 // minted when the template references {{app.api.token}} (#2158), stored encrypted
	AppAPITokenID         string `mapstructure:"app-api-token-id" toml:"app-api-token-id" json:"appApiTokenId"`                                       // the token's id in the API token store, to renew and revoke it
	AppAPITokenExpires    string `mapstructure:"app-api-token-expires" toml:"app-api-token-expires" json:"appApiTokenExpires"`                        // RFC3339, empty = never
	AppHost               string `mapstructure:"app-host" toml:"app-host" json:"appHost"`
	AppHostsIPV6          string `mapstructure:"app-hosts-ipv6" toml:"app-hosts-ipv6" json:"appHostsIpv6"`
	AppPort               string `mapstructure:"app-port" toml:"app-port" json:"appPort"`
	AppDbUser             string `mapstructure:"app-db-user" toml:"app-db-user" json:"appDbUser" groups:"apps"`
	AppDbPass             string `secret:"true" mapstructure:"app-db-pass" toml:"app-db-pass" json:"appDbPass" groups:"apps"`
	AppDbSchema           string `mapstructure:"app-db-schema" toml:"app-db-schema" json:"appDbSchema" groups:"apps"`
	// AppDbAutoCreate (#1870): the app asks the cluster for its own schema, user and password
	// ({{app.db.*}} template keys); created at provision, never on foreign objects.
	AppDbAutoCreate bool `mapstructure:"app-db-auto-create" toml:"app-db-auto-create" json:"appDbAutoCreate" groups:"apps"`
	// AppDbOwned: the ownership mark, set by the provision that created the schema and the user;
	// without it an existing schema or user is never touched (APPERR008).
	AppDbOwned    bool `mapstructure:"app-db-owned" toml:"app-db-owned" json:"appDbOwned" groups:"apps"`
	AppS3Provider bool `mapstructure:"app-s3-provider" toml:"app-s3-provider" json:"appS3Provider"`
	// AppStateful: the app holds data (minio, a storage service), so it is accounted on the
	// Database profile as whole DBU (reserved in the DBU pool, billed at the DBU price), not
	// as APU. A template default (cloud18-templates minio) inherited at creation, overridable
	// per app in the GUI.
	AppStateful bool `mapstructure:"app-stateful" toml:"app-stateful" json:"appStateful"`
	// ProvAppDbCredentials: the app receives the cluster's database root password
	// (MYSQL_ROOT_PASSWORD from the cluster's env secret), like the cluster's database
	// servers. For an app that is part of the database itself: a ColumnStore PM, deployed
	// as an app for its active-passive DRBD placement (#2002). Set by its template.
	ProvAppDbCredentials bool `mapstructure:"prov-app-db-credentials" toml:"prov-app-db-credentials" json:"provAppDbCredentials"`
	// AppMonitorMode: how an app without a route is probed. "port" (default) connects to
	// app-port over TCP; "ping" sends an ICMP echo to the app host, for a process that
	// listens on nothing (ERPNext worker and scheduler, #1919). The port stays the identity.
	// "http" and "https" send a GET to <mode>://<app-host>:<app-port><app-monitor-path> and
	// expect app-monitor-expect-status, for a web service that accepts connections and may
	// never answer (#2209); a full app-host name (with a dot) is called as is. "https-cert"
	// is https that also verifies the certificate and its expiry (app-monitor-cert-expire-days).
	AppMonitorMode string `mapstructure:"app-monitor-mode" toml:"app-monitor-mode" json:"appMonitorMode" groups:"apps"`
	// AppIPv6ForwardPorts: the ports (space-separated, at most 8) an image listens on in IPv4 only
	// (Manticore: 9306 9308 9312) that the app's service forwards from its IPv6 addresses to
	// 127.0.0.1, so the app answers on an IPv6-only network (RapidSpace). Empty: no forward. Set
	// by the template; the cluster's prov-app-ipv6-forward switches it off. Applied by a
	// reprovision of the app (app_ipv6_forward.go).
	AppIPv6ForwardPorts string `mapstructure:"app-ipv6-forward-ports" toml:"app-ipv6-forward-ports" json:"appIpv6ForwardPorts"`
	// AppMonitorPath: the path of the http/https check (default "/"), like a route's monitor path.
	AppMonitorPath string `mapstructure:"app-monitor-path" toml:"app-monitor-path" json:"appMonitorPath"`
	// AppMonitorExpectStatus: the accepted status codes of the http/https check (default
	// "200"), same syntax as a route's monitor expect-status.
	AppMonitorExpectStatus string `mapstructure:"app-monitor-expect-status" toml:"app-monitor-expect-status" json:"appMonitorExpectStatus"`
	// AppMonitorCertExpireDays: in app-monitor-mode https-cert, the certificate warns when it
	// expires within this many days (0: 14).
	AppMonitorCertExpireDays int `mapstructure:"app-monitor-cert-expire-days" toml:"app-monitor-cert-expire-days" json:"appMonitorCertExpireDays"`
	// AppMonitorInterval: seconds between two runs of the app's check while it passes (#2362):
	// the app-monitor-mode probe of an app without a route, and the default of its routes'
	// monitor interval (0: 60). A failing check runs at every monitoring tick until it passes.
	AppMonitorInterval int `mapstructure:"app-monitor-interval" toml:"app-monitor-interval" json:"appMonitorInterval"`
	// AppMonitorOnly: the app was added without image nor template to watch a service that
	// runs elsewhere (#2209): checked by app-monitor-mode, never provisioned, reserves no plan unit.
	AppMonitorOnly bool `mapstructure:"app-monitor-only" toml:"app-monitor-only" json:"appMonitorOnly"`
	// AppConfigVersion is the explicit persisted migration marker stamped by
	// cluster.CanonicalizeAppContent. 0/missing means unflagged legacy (V1)
	// content; AppConfigVersionV2 means content already matches the V1 -> V2
	// migration baseline and does not need re-canonicalizing for shape alone.
	AppConfigVersion int `mapstructure:"app-config-version" toml:"app-config-version" json:"appConfigVersion"`
	// ProvAppTemplateVersion: the version of prov-app-template the app was rendered from, the
	// checksum of the template's content (sha256:<hex>, APP_CONFIG_SECTION.md). Recorded at a
	// creation and at a reset from the template; an app saved before it records the template's
	// version of the first drift check. The template's version moves on: APPERR019 (drift).
	ProvAppTemplateVersion string `mapstructure:"prov-app-template-version" toml:"prov-app-template-version" json:"provAppTemplateVersion"`
	// ProvAppTemplateOverrides: the keys an operator set on purpose on this app, kept over a reset
	// from the template (the preserved variables of the database, for an app): a template-owned
	// setting by its name (prov-app-memory), a deployment variable as variables.<NAME>.
	ProvAppTemplateOverrides []string    `mapstructure:"prov-app-template-overrides" toml:"prov-app-template-overrides" json:"provAppTemplateOverrides"`
	Deployment               *Deployment `mapstructure:"deployment" toml:"deployment" json:"deployment" groups:"apps"`
}

// IsMonitorOnly: see AppMonitorOnly (#2209).
func (appcnf *AppConfig) IsMonitorOnly() bool {
	return appcnf != nil && appcnf.AppMonitorOnly
}

func (appcnf *AppConfig) GetDeploymentVariables(name string) *VariableMapping {
	for _, v := range appcnf.Deployment.Variables {
		if v.Name == name {
			return &v
		}
	}

	return nil
}

type AgentVariable struct {
	Agent string `mapstructure:"agent" toml:"agent" json:"agent"`
	Value string `mapstructure:"value" toml:"value" json:"value"`
}

// AgentVariableName is the key of a variable's per-agent value in the orchestrator's secret
// and config objects and in the credential stores: <name>@<agent>.
func AgentVariableName(name, agent string) string {
	return name + "@" + agent
}

type AVSlice []AgentVariable

func (old AVSlice) Merge(new AVSlice, addFunc func(new AgentVariable) AgentVariable, updateFunc func(old, new AgentVariable) AgentVariable) AVSlice {
	agentMap := make(map[string]AgentVariable)
	addMap := make(map[string]bool)
	for _, av := range new {
		agentMap[av.Agent] = av // Update or add the agent variable
		addMap[av.Agent] = true
	}
	for _, av := range old {
		if newVal, exists := agentMap[av.Agent]; exists {
			addMap[av.Agent] = false // Mark as not added

			// If the value is different, we may want to update it
			if newVal.Value != av.Value {
				// If updateFunc is provided, use it to update the value
				if updateFunc != nil {
					agentMap[av.Agent] = updateFunc(av, agentMap[av.Agent])
				}
			}
		}
	}

	var merged AVSlice
	for agent, av := range agentMap {
		if addMap[agent] && addFunc != nil {
			// If addFunc is provided, use it to add the agent variable
			merged = append(merged, addFunc(av))
		} else {
			merged = append(merged, av)
		}
	}

	return merged
}

type WorkLoad struct {
	DBTableSize   int64   `json:"dbTableSize"`
	DBIndexSize   int64   `json:"dbIndexSize"`
	Connections   int     `json:"connections"`
	QPS           int64   `json:"qps"`
	CpuThreadPool float64 `json:"cpuThreadPool"`
	CpuUserStats  float64 `json:"cpuUserStats"`
	BusyTime      string
}

type ConfigVariableType struct {
	Id        int    `json:"id"`
	Name      string `json:"name"`
	Available bool   `json:"available"`
	Label     string `json:"label"`
}

type Secret struct {
	OldValue string
	Value    string
	// Crypted caches the ciphertext for Value so periodic config saves reuse
	// it instead of re-encrypting with a fresh random IV on every save (which
	// made every saved file differ and churned git config sync). Invalidated
	// naturally whenever the Secret is replaced on a runtime change.
	Crypted string
}

type Partner struct {
	Id          int
	Name        string
	IsDbops     int
	IsSysops    int
	DbopsEmail  string
	SysopsEmail string
	Stars       int
}

// Compliance created in OpenSVC collector and exported as JSON
type Compliance struct {
	Filtersets []ComplianceFilterset `json:"filtersets"`
	Rulesets   []ComplianceRuleset   `json:"rulesets"`
}

// Compliance created in OpenSVC collector and exported as JSON
type ComplianceFilterset struct {
	ID    uint   `json:"id"`
	Stats bool   `json:"fset_stats"`
	Name  string `json:"fset_name"`
}

type ComplianceRuleset struct {
	ID        uint                 `json:"id"`
	Name      string               `json:"ruleset_name"`
	Filter    string               `json:"fset_name"`
	Variables []ComplianceVariable `json:"variables"`
}

type ComplianceVariable struct {
	Value string `json:"var_value"`
	Class string `json:"var_class"`
	Name  string `json:"var_name"`
}

type QueryRule struct {
	Id                   uint32         `json:"ruleId" db:"rule_id"`
	Active               int            `json:"active" db:"active"`
	UserName             sql.NullString `json:"userName" db:"username"`
	SchemaName           sql.NullString `json:"schemaName" db:"schemaname"`
	Digest               sql.NullString `json:"digest" db:"digest"`
	Match_Digest         sql.NullString `json:"matchDigest" db:"match_digest"`
	Match_Pattern        sql.NullString `json:"matchPattern" db:"match_pattern"`
	DestinationHostgroup sql.NullInt64  `json:"destinationHostgroup" db:"destination_hostgroup"`
	MirrorHostgroup      sql.NullInt64  `json:"mirrorHostgroup" db:"mirror_hostgroup"`
	Multiplex            sql.NullInt64  `json:"multiplex" db:"multiplex"`
	Proxies              string         `json:"proxies" db:"proxies"`
}

// DefaultBackupMyLoaderOptions is the shipped value of backup-myloader-options (the flag default, server/server.go).
// The restore code compares the configured value with it before adapting a MyLoader option that the myloader
// release in use no longer takes (cluster/cluster_tool.go).
const DefaultBackupMyLoaderOptions = "--overwrite-tables --verbose=3 --innodb-optimize-keys=skip --max-threads-for-schema-creation=1 --max-threads-for-index-creation=1"

type MyDumperMetaData struct {
	MetaDir        string    `json:"metadir" db:"metadir"`
	StartTimestamp time.Time `json:"start_timestamp" db:"start_timestamp"`
	BinLogFileName string    `json:"log_filename" db:"log_filename"`
	BinLogFilePos  uint64    `json:"log_pos" db:"log_pos"`
	BinLogUuid     string    `json:"log_uuid" db:"log_uuid"`
	EndTimestamp   time.Time `json:"end_timestamp" db:"end_timestamp"`
}

type ConfVersion struct {
	ConfInit     Config `json:"-"`
	ConfDecode   Config `json:"-"`
	ConfDynamic  Config `json:"-"`
	ConfImmuable Config `json:"-"`
}

const (
	OpenSVCTopologyFailover string = "failover"
	OpenSVCTopologyFlex     string = "flex"
)

// Log levels
const (
	LvlInfo = "INFO"
	LvlWarn = "WARN"
	LvlErr  = "ERROR"
	LvlDbg  = "DEBUG"
)

// Log levels
const (
	NumLvlError = 1
	NumLvlWarn  = 2
	NumLvlInfo  = 3
	NumLvlDebug = 4
)

const (
	ConstStreamingSubDir string = "backups"
)

// DefaultProvDiskSize is the default of prov-db-disk-size and prov-proxy-disk-size: the one
// place it is written. The flag registration and every fallback for an unusable size use it.
const DefaultProvDiskSize = "20G"

// DefaultProvDbHostImageURL and DefaultProvDbHostImageChecksum are the defaults of
// prov-db-host-image-url and prov-db-host-image-checksum: the cloud image a missing Proxmox
// template is built from. A dated Debian 12 genericcloud amd64 build (Debian keeps every dated
// build since 2023, so the URL never moves) and the SHA-512 Debian publishes for that exact file
// in the SHA512SUMS of its directory: pinned in the release, so a mirror or a man in the middle
// cannot serve another file, and every replication-manager of a release builds the same template.
// Proxmox verifies the checksum at the download, before anything is created from the image.
const (
	DefaultProvDbHostImageURL      = "https://cloud.debian.org/images/cloud/bookworm/20261209-2687/debian-12-genericcloud-amd64-20261209-2687.qcow2"
	DefaultProvDbHostImageChecksum = "b2d62a18c4b9101f7c554b23488933d8bd7dffcfc5c0da3126b541601381bab4cd63fd12c75b25dd1cd3fbbcc43a98f796815daedd8f0e73c96e504c047292ab"
)

// Backup archive mode picker: selects the Restic archive backend (or disables it).
const (
	ConstBackupArchiveModeNone        string = "none"
	ConstBackupArchiveModeResticLocal string = "restic-local"
	ConstBackupArchiveModeResticAws   string = "restic-aws"
	ConstBackupArchiveModeResticSftp  string = "restic-sftp"
)

// Restic S3 mode selector: controls which S3 configuration fields are authoritative.
const (
	ConstResticS3ModeAuto   string = "auto"
	ConstResticS3ModeNew    string = "new"
	ConstResticS3ModeLegacy string = "legacy"
)

// App sizing modes: unit = credit-based/App Unit sizing; manual = direct resource editing.
const (
	AppSizingModeUnit   = "unit"
	AppSizingModeManual = "manual"
)

// The App Unit == APU quantities are NOT constants any more: they are the ResourceManager's
// Compute ratio, fed from resource-manager-ratio-apu (Cluster.computeRatioInts).
const (
	ConstProxyMaxscale    string = "maxscale"
	ConstProxyHaproxy     string = "haproxy"
	ConstProxySqlproxy    string = "proxysql"
	ConstProxyJanitor     string = "proxyjanitor"
	ConstProxySpider      string = "shardproxy"
	ConstProxyExternal    string = "extproxy"
	ConstProxyMysqlrouter string = "mysqlrouter"
	ConstProxySphinx      string = "sphinx"
	ConstProxyMyProxy     string = "myproxy"
	ConstProxyConsul      string = "consul"
)

type ServicePlan struct {
	Id            int     `json:"id,string"`
	Plan          string  `json:"plan"`
	DbMemory      int     `json:"dbmemory,string"`
	DbCores       int     `json:"dbcores,string"`
	DbDataSize    int     `json:"dbdatasize,string"`
	DbSystemSize  int     `json:"dbsystemsize,string"`
	DbIops        int     `json:"dbiops,string"`
	PrxDataSize   int     `json:"prxdatasize,string"`
	PrxCores      int     `json:"prxcores,string"`
	InfraCost     float64 `json:"infracost,string"`
	LicenceCost   float64 `json:"licencecost,string"`
	DbaCost       float64 `json:"dbacost,string"`
	SysCost       float64 `json:"syscost,string"`
	Devise        string  `json:"devise"`
	CPU           string  `json:"cpu"`
	CPUFreq       string  `json:"dbcpufreq"`
	Infra         string  `json:"infra"`
	Zone          string  `json:"zone"`
	DC            string  `json:"dc"`
	ResponseTime  float64 `json:"gti,string"`
	RepairTime    float64 `json:"gtr,string"`
	ProvisionTime float64 `json:"provtime,string"`
	PromotionPct  float64 `json:"promo,string"`
	BP            float64 `json:"bp,string"`
	Certs         string  `json:"certs"`
	ExtDbOps      string  `json:"extdbops"`
	ExtSysOps     string  `json:"extsysops"`
}

type DockerTag struct {
	Results []TagResult `json:"results"`
}

type TagResult struct {
	Name   string `json:"name"`
	Digest string `json:"digest,omitempty"` // present in the back-office delivered list, absent in the embedded one
}

type DockerRepo struct {
	Name  string    `json:"name"`
	Image string    `json:"image"`
	Tags  DockerTag `json:"tags"`
	// Distribution is how to install the product outside a container (package repositories per
	// OS family, deploy methods), optional: catalog_distribution.go
	Distribution *Distribution `json:"distribution,omitempty"`
}

type DockerRepos struct {
	Repos []DockerRepo `json:"repos"`
}

// sortDockerTagsDesc sorts Docker tag results by semantic version descending.
// Tags starting with a number sort before non-numeric tags (e.g. "latest", "noble").
// Within numeric tags, version parts are compared numerically: 11.8.6 > 11.8.5 > 11.8.10.
func sortDockerTagsDesc(tags []TagResult) {
	slices.SortFunc(tags, func(a, b TagResult) int {
		return compareDockerTagDesc(a.Name, b.Name)
	})
}

func compareDockerTagDesc(a, b string) int {
	partsA := strings.Split(a, ".")
	partsB := strings.Split(b, ".")

	// Tags starting with a digit sort before non-numeric tags
	aNumeric := len(partsA) > 0 && len(partsA[0]) > 0 && partsA[0][0] >= '0' && partsA[0][0] <= '9'
	bNumeric := len(partsB) > 0 && len(partsB[0]) > 0 && partsB[0][0] >= '0' && partsB[0][0] <= '9'
	if aNumeric && !bNumeric {
		return -1
	}
	if !aNumeric && bNumeric {
		return 1
	}
	if !aNumeric && !bNumeric {
		return strings.Compare(a, b)
	}

	// Compare version parts numerically
	maxLen := len(partsA)
	if len(partsB) > maxLen {
		maxLen = len(partsB)
	}
	for i := 0; i < maxLen; i++ {
		var sa, sb string
		if i < len(partsA) {
			sa = partsA[i]
		}
		if i < len(partsB) {
			sb = partsB[i]
		}
		// Split on dash for suffixes like "11.8.6-noble"
		numA, suffA, _ := strings.Cut(sa, "-")
		numB, suffB, _ := strings.Cut(sb, "-")

		na, errA := strconv.Atoi(numA)
		nb, errB := strconv.Atoi(numB)
		if errA == nil && errB == nil {
			if na != nb {
				return nb - na // descending
			}
			// Same number, compare suffix (empty suffix = plain version, sorts first)
			if suffA != suffB {
				if suffA == "" {
					return -1
				}
				if suffB == "" {
					return 1
				}
				return strings.Compare(suffA, suffB)
			}
		} else {
			cmp := strings.Compare(sa, sb)
			if cmp != 0 {
				return cmp
			}
		}
	}
	return 0
}

// Stucture to hold header of mytop
type TopMetrics struct {
	Name  string `json:"name"`
	Value int    `json:"value"`
}
type TopGraph struct {
	Name string       `json:"name"`
	Data []TopMetrics `json:"data"`
}
type TopHeader struct {
	Graphs []TopGraph `json:"graphs"`
}

type ServerTop struct {
	Id          string                 `json:"id"`
	Url         string                 `json:"url"`
	Header      TopHeader              `json:"header"`
	Processlist []dbhelper.Processlist `json:"processlist"`
}

const (
	VaultConfigStoreV2 string = "config_store_v2"
	VaultDbEngine      string = "database_engine"
)

/* replaced by v3.Tag
type Tag struct {
	Id       uint   `json:"id"`
	Name     string `json:"name"`
	Category string `json:"category"`
}
*/

const (
	ExternalActive  string = "active"
	ExternalPending string = "pending"
	ExternalQuote   string = "quote"
)

const (
	ConstOrchestratorOpenSVC    string = "opensvc"
	ConstOrchestratorKubernetes string = "kube"
	ConstOrchestratorSlapOS     string = "slapos"
	ConstOrchestratorLocalhost  string = "local"
	ConstOrchestratorOnPremise  string = "onpremise"
	// ConstOrchestratorProxmox is the Proxmox VE type: the script contract run with the
	// delivered orchestrator-proxmox (the VM, through the Proxmox API; an enterprise plugin), the
	// on-premise service operations (SSH into the guest) for the rest.
	ConstOrchestratorProxmox string = "proxmox"
	// ConstOrchestratorScript is the client's executable behind the script contract (section 4
	// of ORCHESTRATOR_INTERFACE.md); ConstOrchestratorOpenStack a delivered executable behind
	// the same contract, declared in an [orchestrator.<name>] block only.
	ConstOrchestratorScript    string = "script"
	ConstOrchestratorOpenStack string = "openstack"

	// DB container memory-cap alignment modes (prov-db-resource-align). The cgroup --memory
	// cap is deliberately set ABOVE the MySQL config memory (prov-db-memory) so mariadbd's
	// real footprint has headroom and is not OOM-killed the instant it exceeds the buffer pool.
	ConstResourceAlignPlan string = "plan" // cap = (prov-service-plan-dbu / nodes) × mem-ratio
	ConstResourceAlignUp   string = "up"   // cap = max-axis DBU from config × mem-ratio (coherence/debug)
	ConstResourceAlignOff  string = "off"  // no alignment: cap = prov-db-memory (legacy)
	// ConstGaleraSSTSocketUser is the unix_socket account the Galera SST authenticates
	// with, the root password never being written in the database configuration
	// (#1960): the donor's mariabackup runs as mysqld's OS user, mysql in every image
	// we deploy (OpenSVC and Kubernetes).
	ConstGaleraSSTSocketUser string = "mysql"
)

// prov-db-dynamic-resize-policy values: WHEN a triggered live memory resize is applied.
const (
	ConstResizePolicyScaleSpeed string = "scale-speed" // apply as saturation dictates, throttled by prov-db-scale-*-speed (default)
	ConstResizePolicyDailyTime  string = "daily-time"  // defer the live memory resize to a fixed daily clock time (prov-db-dynamic-resize-daily-time)
)

const (
	ConstBackupLogicalTypeMysqldump string = "mysqldump"
	ConstBackupLogicalTypeMydumper  string = "mydumper"
	ConstBackupLogicalTypeRiver     string = "internal"
	ConstBackupLogicalTypeDumpling  string = "dumpling"
)

const (
	ConstBackupPhysicalTypeXtrabackup  string = "xtrabackup"
	ConstBackupPhysicalTypeMariaBackup string = "mariabackup"
)

// backup-verification-level values (#2023).
const (
	ConstBackupVerificationLevelIntegrity string = "integrity" // read the backup as a restore would, no database
	ConstBackupVerificationLevelRestore   string = "restore"   // integrity, then a test restore on backup-verification-host
	// ConstBackupVerificationRunHistory: the default backup-verification-run-history
	ConstBackupVerificationRunHistory = 16
	// ConstBackupDiscoveryCandidateMax: the default backup-discovery-candidate-max, the
	// artifacts a backup discovery lists per server
	ConstBackupDiscoveryCandidateMax = 100
)

const (
	ConstBackupBinlogTypeMysqlbinlog string = "mysqlbinlog"
	ConstBackupBinlogTypeSSH         string = "ssh"
	ConstBackupBinlogTypeScript      string = "script"
	ConstBackupBinlogTypeGoMySQL     string = "gomysql"
)

const (
	ConstMarketplacePricingModeCsvServicePlan    string = "csv-service-plan"
	ConstMarketplacePricingModeGlobalUnitPricing string = "global-unit-pricing"
)

/*
This is the list of modules to be used in LogModulePrintF
*/
const (
	ConstLogModGeneral        = 0
	ConstLogModWriterElection = 1
	ConstLogModSST            = 2
	ConstLogModHeartBeat      = 3
	ConstLogModConfigLoad     = 4
	ConstLogModGit            = 5
	ConstLogModBackupStream   = 6
	ConstLogModOrchestrator   = 7
	ConstLogModVault          = 8
	ConstLogModTopology       = 9
	ConstLogModProxy          = 10
	ConstLogModProxySQL       = 11
	ConstLogModHAProxy        = 12
	ConstLogModProxyJanitor   = 13
	ConstLogModMaxscale       = 14
	ConstLogModGraphite       = 15
	ConstLogModPurge          = 16
	ConstLogModTask           = 17
	ConstLogModRestic         = 18
	ConstLogModMailer         = 19
	ConstLogModSupport        = 20
	ConstLogModExternalScript = 21
	ConstLogModStats          = 22
	ConstLogModSQL            = 23
	ConstLogModApp            = 24
	ConstLogModDbErrors       = 25
	ConstLogModDbSlowquery    = 26
	ConstLogModDbOptimize     = 27
	ConstLogModDbAudit        = 28
	ConstLogModDbSqlErrors    = 29
	ConstLogModPlugin         = 30 // generic log-tailer plugin module
	// ConstLogModMaintenance covers planned-operations modules (backup, SST,
	// task execution, purge, orchestrator provisioning). Routed to maintenance.log
	// when configured so operational noise does not pollute the HA main log.
	ConstLogModMaintenance = 31
	ConstLogModArbitration = 32
	// ConstLogModUncategorized marks an HttpMessage whose producer has no
	// module concept at all (e.g. a hand-rolled buffer write that bypasses
	// LogModulePrintf/LogModuleWithFieldsPrintf entirely). Deliberately
	// distinct from ConstLogModGeneral (0): a real general/HA message and
	// "we never classified this" must not collapse into the same filter
	// bucket in the GUI log viewer.
	ConstLogModUncategorized = -1
)

/*
This is the list of modules to be used in LogModulePrintF
*/
const (
	ConstLogNameGeneral        string = "log-general"
	ConstLogNameWriterelection string = "log-writer-election"
	ConstLogNameSST            string = "log-sst"
	ConstLogNameHeartBeat      string = "log-heartbeat"
	ConstLogNameConfigLoad     string = "log-config-load"
	ConstLogNameGit            string = "log-git"
	ConstLogNameBackupStream   string = "log-backup-stream"
	ConstLogNameOrchestrator   string = "log-orchestrator"
	ConstLogNameVault          string = "log-vault"
	ConstLogNameTopology       string = "log-topology"
	ConstLogNameProxy          string = "log-proxy"
	ConstLogNameProxySQL       string = "log-proxysql"
	ConstLogNameHAProxy        string = "log-haproxy"
	ConstLogNameProxyJanitor   string = "log-proxy-janitor"
	ConstLogNameMaxscale       string = "log-maxscale"
	ConstLogNameGraphite       string = "log-graphite"
	ConstLogNamePurge          string = "log-binlog-purge"
	ConstLogNameTask           string = "log-task"
	ConstLogNameRestic         string = "log-restic"
	ConstLogNameMailer         string = "log-mailer"
	ConstLogNameExternalScript string = "log-external-script"
	ConstLogNameLogSQL         string = "log-sql"
	ConstLogNameSupport        string = "log-support"
	ConstLogNameStats          string = "log-stats"
	ConstLogNameApp            string = "log-app"
	ConstLogNameDbErrors       string = "log-database-errors"
	ConstLogNameDbSlowquery    string = "log-database-slowquery"
	ConstLogNameDbOptimize     string = "log-database-optimize"
	ConstLogNameDbAuditlog     string = "log-database-auditlog"
	ConstLogNameDbSqlError     string = "log-database-sqlerrorlog"
	ConstLogNamePlugin         string = "log-plugin" // generic log-tailer plugin module
	ConstLogNameArbitration    string = "log-arbitration"
)

/*
This is the list of task to be used in Task struct and Task table
*/
type TaskName string

const (
	ConstTaskDump               TaskName = "mysqldump"
	ConstTaskMydumper           TaskName = "mydumper"
	ConstTaskXB                 TaskName = "xtrabackup"
	ConstTaskMB                 TaskName = "mariabackup"
	ConstTaskPgDump             TaskName = "pgdump"           // PostgreSQL logical backup, pg_dumpall run by the jobs sidecar
	ConstTaskPgBaseBackup       TaskName = "pgbasebackup"     // PostgreSQL physical backup, pg_basebackup run by the jobs sidecar
	ConstTaskPgStandby          TaskName = "pgstandby"        // PostgreSQL: the jobs sidecar arms the next start as a standby of the given primary
	ConstTaskPgReseed           TaskName = "pgreseed"         // PostgreSQL: the jobs sidecar arms the next start to re-seed from the given primary
	ConstTaskPgSchemaSync       TaskName = "pgschemasync"     // PostgreSQL logical replication: the jobs sidecar creates on this subscriber the published tables it misses
	ConstTaskPgRestore          TaskName = "pgrestore"        // PostgreSQL: the jobs sidecar receives the stored physical backup and arms the next start to restore it
	ConstTaskPgReseedLogical    TaskName = "pgreseedlogical"  // PostgreSQL logical replication: the jobs sidecar re-copies this server from the primary at the snapshot of a new slot
	ConstTaskPgWalArchive       TaskName = "pgwalarchive"     // PostgreSQL: the jobs sidecar ships an archived WAL segment to replication-manager (the binlog copy of PostgreSQL)
	ConstTaskPgRestoreLogical   TaskName = "pgrestorelogical" // PostgreSQL: the jobs sidecar receives the stored logical backup and replays it
	ConstTaskError              TaskName = "errorlog"
	ConstTaskSlowQuery          TaskName = "slowquery"
	ConstTaskSqlError           TaskName = "sqlerrorlog"
	ConstTaskAuditLog           TaskName = "auditlog"
	ConstTaskZFS                TaskName = "zfssnapback"
	ConstTaskOptimize           TaskName = "optimize"
	ConstTaskAriaPack           TaskName = "ariapack"       // the jobs container packs the Aria tables of the pending CDC pack requests (aria_pack, aria_chk -rq on closed files)
	ConstTaskCpimport           TaskName = "cpimport"       // the jobs container loads a CDC version's ColumnStore table with cpimport, its rows read from the replication plugin's receiver
	ConstTaskMariadbUpgrade     TaskName = "mariadbupgrade" // the jobs container runs mariadb-upgrade (mysql_upgrade) --upgrade-system-tables, #2022
	ConstTaskReseedXB           TaskName = "reseedxtrabackup"
	ConstTaskReseedMB           TaskName = "reseedmariabackup"
	ConstTaskReseedDump         TaskName = "reseedmysqldump"
	ConstTaskReseedMydumper     TaskName = "reseedmydumper"
	ConstTaskFlashXB            TaskName = "flashbackxtrabackup"
	ConstTaskFlashMB            TaskName = "flashbackmariadbackup"
	ConstTaskFlashDump          TaskName = "flashbackmysqldump"
	ConstTaskFlashMydumper      TaskName = "flashbackmydumper"
	ConstTaskStop               TaskName = "stop"
	ConstTaskRestart            TaskName = "restart"
	ConstTaskStart              TaskName = "start"
	ConstTaskPrintCurrentConfig TaskName = "printdefault-current"
	ConstTaskPrintDummyConfig   TaskName = "printdefault-dummy"
	ConstTaskJobsCheck          TaskName = "jobs-check"
	ConstTaskJobsUpgrade        TaskName = "jobs-upgrade"
)

// TaskExecCapability defines what execution modes a task supports.
type TaskExecCapability int

const (
	TaskCapLocalOnly  TaskExecCapability = iota // Can only run locally in repman (e.g. analyze)
	TaskCapRemoteOnly                           // Can only run remotely via dbjobs (e.g. systemctl, physical backup)
	TaskCapBoth                                 // User decides via config (e.g. mysqldump, optimize)
)

// TaskDef describes a task's execution capabilities and default mode.
type TaskDef struct {
	Name          TaskName
	Capability    TaskExecCapability
	DefaultRemote bool // When Capability is TaskCapBoth, true = remote by default
}

// TaskRegistry defines each task's execution capabilities.
//
// LocalOnly:  repman always executes directly — no dbjobs dispatch possible.
// RemoteOnly: dbjobs always executes on the DB host — needs filesystem/systemctl access.
// Both:       user chooses via scheduler-jobs-exec-{task} config (default in DefaultRemote).
var TaskRegistry = map[TaskName]TaskDef{
	// RemoteOnly — requires DB host filesystem or system access
	ConstTaskXB: {Name: ConstTaskXB, Capability: TaskCapRemoteOnly},
	ConstTaskMB: {Name: ConstTaskMB, Capability: TaskCapRemoteOnly},
	// PostgreSQL tools run in the jobs sidecar of the PostgreSQL service
	ConstTaskPgDump:           {Name: ConstTaskPgDump, Capability: TaskCapRemoteOnly},
	ConstTaskPgBaseBackup:     {Name: ConstTaskPgBaseBackup, Capability: TaskCapRemoteOnly},
	ConstTaskPgStandby:        {Name: ConstTaskPgStandby, Capability: TaskCapRemoteOnly},
	ConstTaskPgReseed:         {Name: ConstTaskPgReseed, Capability: TaskCapRemoteOnly},
	ConstTaskPgSchemaSync:     {Name: ConstTaskPgSchemaSync, Capability: TaskCapRemoteOnly},
	ConstTaskPgRestore:        {Name: ConstTaskPgRestore, Capability: TaskCapRemoteOnly},
	ConstTaskPgReseedLogical:  {Name: ConstTaskPgReseedLogical, Capability: TaskCapRemoteOnly},
	ConstTaskPgWalArchive:     {Name: ConstTaskPgWalArchive, Capability: TaskCapRemoteOnly},
	ConstTaskPgRestoreLogical: {Name: ConstTaskPgRestoreLogical, Capability: TaskCapRemoteOnly},
	ConstTaskReseedXB:         {Name: ConstTaskReseedXB, Capability: TaskCapRemoteOnly},
	ConstTaskReseedMB:         {Name: ConstTaskReseedMB, Capability: TaskCapRemoteOnly},
	ConstTaskFlashXB:          {Name: ConstTaskFlashXB, Capability: TaskCapRemoteOnly},
	ConstTaskFlashMB:          {Name: ConstTaskFlashMB, Capability: TaskCapRemoteOnly},
	// Both — orchestrator API (OpenSVC/K8S) handles locally, dbjobs uses systemctl
	ConstTaskRestart:   {Name: ConstTaskRestart, Capability: TaskCapBoth, DefaultRemote: true},
	ConstTaskStop:      {Name: ConstTaskStop, Capability: TaskCapBoth, DefaultRemote: true},
	ConstTaskStart:     {Name: ConstTaskStart, Capability: TaskCapBoth, DefaultRemote: true},
	ConstTaskError:     {Name: ConstTaskError, Capability: TaskCapRemoteOnly},
	ConstTaskSlowQuery: {Name: ConstTaskSlowQuery, Capability: TaskCapRemoteOnly},
	ConstTaskSqlError:  {Name: ConstTaskSqlError, Capability: TaskCapRemoteOnly},
	ConstTaskAuditLog:  {Name: ConstTaskAuditLog, Capability: TaskCapRemoteOnly},
	ConstTaskZFS:       {Name: ConstTaskZFS, Capability: TaskCapRemoteOnly},
	// the upgrade tool of the server's own release: the database image's, in its jobs container
	ConstTaskMariadbUpgrade: {Name: ConstTaskMariadbUpgrade, Capability: TaskCapRemoteOnly},
	// aria_pack and aria_chk on the closed table files: next to the datadir, in the jobs container
	ConstTaskAriaPack:           {Name: ConstTaskAriaPack, Capability: TaskCapRemoteOnly},
	// cpimport of the engines bundle's ColumnStore, beside the server's ColumnStore volumes
	ConstTaskCpimport: {Name: ConstTaskCpimport, Capability: TaskCapRemoteOnly},
	ConstTaskJobsCheck:          {Name: ConstTaskJobsCheck, Capability: TaskCapRemoteOnly},
	ConstTaskJobsUpgrade:        {Name: ConstTaskJobsUpgrade, Capability: TaskCapRemoteOnly},
	ConstTaskPrintCurrentConfig: {Name: ConstTaskPrintCurrentConfig, Capability: TaskCapRemoteOnly},
	ConstTaskPrintDummyConfig:   {Name: ConstTaskPrintDummyConfig, Capability: TaskCapRemoteOnly},

	// Both — user can choose local (repman) or remote (dbjobs)
	ConstTaskDump:     {Name: ConstTaskDump, Capability: TaskCapBoth, DefaultRemote: false},
	ConstTaskOptimize: {Name: ConstTaskOptimize, Capability: TaskCapBoth, DefaultRemote: true},
	// LocalOnly — repman runs these itself (the mydumper backup, the logical reseed and
	// flashback restore); dbjobs has no path for them, so listing them in
	// scheduler-jobs-exec-remote must not dispatch them (WARN0279 says it is ignored).
	ConstTaskMydumper:   {Name: ConstTaskMydumper, Capability: TaskCapLocalOnly},
	ConstTaskReseedDump: {Name: ConstTaskReseedDump, Capability: TaskCapLocalOnly},
	ConstTaskFlashDump:  {Name: ConstTaskFlashDump, Capability: TaskCapLocalOnly},
}

// IsRemoteTask returns true if the task should be dispatched to the dbjobs
// script given the current configuration. For TaskCapBoth tasks, it checks
// the user override map; if absent, falls back to the DefaultRemote field.
func IsRemoteTask(task TaskName, overrides map[TaskName]bool) bool {
	def, ok := TaskRegistry[task]
	if !ok {
		return false
	}
	switch def.Capability {
	case TaskCapRemoteOnly:
		return true
	case TaskCapLocalOnly:
		return false
	case TaskCapBoth:
		if v, exists := overrides[task]; exists {
			return v
		}
		return def.DefaultRemote
	}
	return false
}

// ParseJobsExecOverrides parses the SchedulerJobsExecRemote comma-separated
// string into the SchedulerJobsExecOverrides map. Tasks listed are forced
// remote (true). Call this after config is loaded.
func (conf *Config) ParseJobsExecOverrides() {
	conf.SchedulerJobsExecOverrides = make(map[TaskName]bool)
	for _, task := range conf.jobsExecRemoteTasks() {
		if def, ok := TaskRegistry[task]; ok && def.Capability == TaskCapBoth {
			conf.SchedulerJobsExecOverrides[task] = true
		}
	}
}

// jobsExecRemoteTasks returns the task names listed in SchedulerJobsExecRemote.
func (conf *Config) jobsExecRemoteTasks() []TaskName {
	var tasks []TaskName
	for _, s := range strings.Split(conf.SchedulerJobsExecRemote, ",") {
		if task := TaskName(strings.TrimSpace(s)); task != "" {
			tasks = append(tasks, task)
		}
	}
	return tasks
}

// JobsExecRemoteIgnored returns the tasks listed in SchedulerJobsExecRemote that
// ParseJobsExecOverrides ignores (unknown, local-only or remote-only: listing them
// changes nothing), and the tasks that can be listed (TaskCapBoth), both sorted.
func (conf *Config) JobsExecRemoteIgnored() (ignored []string, allowed []string) {
	for _, task := range conf.jobsExecRemoteTasks() {
		if def, ok := TaskRegistry[task]; !ok || def.Capability != TaskCapBoth {
			ignored = append(ignored, string(task))
		}
	}
	for name, def := range TaskRegistry {
		if def.Capability == TaskCapBoth {
			allowed = append(allowed, string(name))
		}
	}
	sort.Strings(ignored)
	sort.Strings(allowed)
	return ignored, allowed
}

/*
This is the list of graphite template
*/
// plugin-upgrade (an instance setting, like the plugins' delivery): when a plugin takes a new
// build of its binary that the pull sync installed. A plugin run at each check (a monitoring or
// log plugin) takes it at its next run whatever the mode; the mode governs a plugin that runs as a
// long-lived process (a replication plugin). auto: at once, restarted cleanly at its checkpoint
// once no load, rebuild or restore would be lost; restart: at its next restart (a crash, a config
// change, a stop and start); request: when the operator asks for it (planned: the API refuses it
// until the upgrade action exists).
const (
	PluginUpgradeAuto    = "auto"
	PluginUpgradeRestart = "restart"
	PluginUpgradeRequest = "request"
)

// PluginUpgradeMode is plugin-upgrade as it applies: auto when unset; any other value is a mode
// that never restarts a running plugin by itself.
func (conf *Config) PluginUpgradeMode() string {
	switch conf.PluginUpgrade {
	case "", PluginUpgradeAuto:
		return PluginUpgradeAuto
	case PluginUpgradeRequest:
		return PluginUpgradeRequest
	default:
		return PluginUpgradeRestart
	}
}

const (
	ConstGraphiteTemplateNone    = "none"
	ConstGraphiteTemplateMinimal = "minimal"
	ConstGraphiteTemplateGrafana = "grafana"
	ConstGraphiteTemplateAll     = "all"
)

/*
This is the list of topology
*/
const (
	TopoMasterSlave         string = "master-slave"
	TopoUnknown             string = ""
	TopoBinlogServer        string = "binlog-server"
	TopoMultiTierSlave      string = "multi-tier-slave"
	TopoMultiMaster         string = "multi-master"
	TopoMultiMasterRing     string = "multi-master-ring"
	TopoMultiMasterWsrep    string = "multi-master-wsrep"
	TopoMultiMasterGrouprep string = "multi-master-grprep"
	TopoMasterSlavePgLog    string = "master-slave-pg-logical"
	TopoMasterSlavePgStream string = "master-slave-pg-stream"
	TopoActivePassive       string = "active-passive"
	// MariaDB ColumnStore (#2002): the UM is an active-passive server with the mcs tag
	TopoColumnstore string = "columnstore"
)

// GetInstancePATName returns the per-instance GitLab PAT name: the cloud18
// domain triplet plus this instance's unique id. Peers share the GitLab
// account, so a shared token name meant every boot (and daily rotation) of
// either instance rotated — and invalidated — the other's token, breaking
// its git access until its own next restart.
func (conf *Config) GetInstancePATName() string {
	return InstancePATName(conf.Cloud18Domain, conf.Cloud18SubDomain, conf.Cloud18SubDomainZone, conf.ArbitrationSasUniqueId)
}

// InstancePATName is the per-instance name of a Cloud18 GitLab token: domain-subdomain-zone and
// the instance's arbitration unique id, so the peers of an HA pair (same URI) never share one.
func InstancePATName(domain, subdomain, zone string, uniqueID int) string {
	return domain + "-" + subdomain + "-" + zone + "-" + strconv.Itoa(uniqueID)
}

func (conf *Config) GetSecrets() map[string]Secret {
	// to store the flags to encrypt in the git (in Save() function): a copy, read without
	// holding the lock (#2039)
	return conf.Secrets.Snapshot()
}

// SecretKeys are the config keys held as secrets in Conf.Secrets: each is rebuilt from its
// source by RebuildSecrets. A secret is declared by the tag secret:"true" on its field, else a
// reread drops it (#2017, #2075); a server secret is also tagged scope:"server".
var SecretKeys = SecretFieldKeys(reflect.TypeOf(Config{}))

// DecryptSecretsFromConfig rebuilds Conf.Secrets from the config maps: DynamicFlagMap, then
// ImmuableFlagMap, then DefaultFlagMap.
func (conf *Config) DecryptSecretsFromConfig() {
	conf.RebuildSecrets(conf.configSecretSource)
}

// legacyEncryptedURLRe matches exactly what EncryptSecretValue writes for a URL: comma-separated
// parts, each an optional clear prefix up to a ":" (the scheme) and an encrypted token. A plain
// URL that only contains "hash_" somewhere never matches.
var legacyEncryptedURLRe = regexp.MustCompile(`^(?:[^,:]*:)?hash_[0-9a-fA-F]{34,}(?:,(?:[^,:]*:)?hash_[0-9a-fA-F]{34,})*$`)

// DecryptLegacyEncryptedURLs turns back into the URL an alert URL setting that v3.1.47 and
// v3.1.48 saved encrypted ("https:hash_<hex>", the secret form of #2264, which the alert URLs
// no longer have): without it the alert posts to the ciphertext. The next save writes it in plain.
//
// It returns the settings it decrypted, and the settings still holding the encrypted form that
// it could not read: no encryption key, or a value that does not decrypt to a URL (a token the
// key does not open decrypts to bytes, as the cipher has no integrity check; a URL has "://").
func (conf *Config) DecryptLegacyEncryptedURLs() (decrypted []string, unread []string) {
	for _, u := range []struct {
		key   string
		field *string
	}{
		{"alert-slack-url", &conf.SlackURL},
		{"cloud18-alert-slack-url", &conf.Cloud18AlertSlackURL},
		{"alert-teams-url", &conf.TeamsUrl},
		{"alert-teams-proxy-url", &conf.TeamsProxyUrl},
	} {
		if !legacyEncryptedURLRe.MatchString(*u.field) {
			continue
		}
		if conf.SecretKey == nil {
			unread = append(unread, u.key)
			continue
		}
		url := conf.GetDecryptedEmbedded(u.key, *u.field)
		if url == *u.field || !strings.Contains(url, "://") {
			unread = append(unread, u.key)
			continue
		}
		*u.field = url
		decrypted = append(decrypted, u.key)
	}
	return decrypted, unread
}

// flagMapMu guards the content of every DynamicFlagMap and ImmuableFlagMap (#2075). A map
// is shared by the configs that hold it (Config is copied by value, the server keeps them in
// DynamicFlagMaps and ImmuableFlagMaps, a cluster added at runtime gets the default ones) and
// written while repman runs: API setters through the credential chain, the monitor tick
// (inject.toml, Vault token), the peer event replay, the global settings API and the git
// setup (ImmuableFlagMap); the save, the reloads and the credential chain read them. A map
// read during a write is a fatal error that stops repman (F2): every read and write of these
// maps' content goes through the functions below, held only for the map access itself.
var flagMapMu sync.RWMutex

// GetDynamicFlag reads key from the dynamic config map.
func (conf *Config) GetDynamicFlag(key string) (interface{}, bool) {
	flagMapMu.RLock()
	defer flagMapMu.RUnlock()
	v, ok := conf.DynamicFlagMap[key]
	return v, ok
}

// SetDynamicFlag writes key into the dynamic config map, created when there is none.
func (conf *Config) SetDynamicFlag(key string, value interface{}) {
	flagMapMu.Lock()
	defer flagMapMu.Unlock()
	if conf.DynamicFlagMap == nil {
		conf.DynamicFlagMap = make(map[string]interface{})
	}
	conf.DynamicFlagMap[key] = value
}

// DeleteDynamicFlag removes key from the dynamic config map.
func (conf *Config) DeleteDynamicFlag(key string) {
	flagMapMu.Lock()
	defer flagMapMu.Unlock()
	delete(conf.DynamicFlagMap, key)
}

// CopyDynamicFlags returns a copy of a dynamic config map, to range over without the lock.
func CopyDynamicFlags(m map[string]interface{}) map[string]interface{} {
	flagMapMu.RLock()
	defer flagMapMu.RUnlock()
	out := make(map[string]interface{}, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// GetImmuableFlag reads key from the immutable config map (the files repman never writes).
func (conf *Config) GetImmuableFlag(key string) (interface{}, bool) {
	flagMapMu.RLock()
	defer flagMapMu.RUnlock()
	v, ok := conf.ImmuableFlagMap[key]
	if !ok && IsAliasKey(key) {
		// the map keeps a legacy name's value under the current name
		v, ok = conf.ImmuableFlagMap[CanonicalKey(key)]
	}
	return v, ok
}

// Cloud18ForSaleOptOutAllowed tells whether this instance may hide the clusters for sale
// (cloud18-disable-for-sale, the "no noise" option): a paying customer only, a Developer, Support or
// Support and Services plan, or a licence (#2268). The free and partner plans see what the
// marketplace sells (a partner may get its own "only my clusters for sale" switch one day).
func (conf *Config) Cloud18ForSaleOptOutAllowed() bool {
	switch conf.Cloud18SubscriptionPlan {
	case "developer", "support", "support-services":
		return true
	}
	return strings.TrimSpace(conf.Cloud18LicenseFile) != ""
}

// ImmuableFlagValues maps each key the immutable configuration sets to the value it sets there,
// as text, for the GUI's lock tooltips (#2268). A secret's value is never sent (F10): it is
// SecretMask, as on every API path, and so is a key whose name says it holds one.
func (conf *Config) ImmuableFlagValues() map[string]string {
	flagMapMu.RLock()
	values := make(map[string]string, len(conf.ImmuableFlagMap))
	for k, v := range conf.ImmuableFlagMap {
		values[k] = fmt.Sprint(v)
	}
	flagMapMu.RUnlock()
	for k, v := range values {
		// a legacy name of a secret (rpluser) is masked like the secret it stands for
		if _, secret := conf.Secrets.Lookup(CanonicalKey(k)); secret || looksLikeSecretKey(k) || urlWithPassword.MatchString(v) {
			values[k] = SecretMask
		}
	}
	return values
}

// urlWithPassword: a value carrying credentials in a URL (scheme://user:password@host, or a
// token alone, scheme://TOKEN@host), masked whatever its key; a user@host URL is masked too
// (over-masking is cheap).
var urlWithPassword = regexp.MustCompile(`://[^/@\s]+@`)

// IsSecretSetting says whether a setting must never leave the instance in any form, its value
// removed rather than masked (a masked value still tells its length): a key of the secret registry
// (Secrets, SecretKeys), a key whose name says it holds one, or a value carrying credentials in a
// URL. The context Vigie sends to its plugin, and to an external provider, is redacted with it.
func (conf *Config) IsSecretSetting(key, value string) bool {
	if _, secret := conf.Secrets.Lookup(CanonicalKey(key)); secret {
		return true
	}
	for _, k := range SecretKeys {
		if k == key {
			return true
		}
	}
	return looksLikeSecretKey(key) || urlWithPassword.MatchString(value)
}

// looksLikeSecretKey: a key whose name says it holds a secret (password, pass, pwd, credential,
// secret, token, auth...), masked even when the secret registry does not know it (defence in depth
// for the lock tooltips: over-masking is cheap).
func looksLikeSecretKey(key string) bool {
	k := strings.ToLower(key)
	for _, word := range []string{"pass", "pwd", "credential", "secret", "token", "auth", "private-key", "api-key"} {
		if strings.Contains(k, word) {
			return true
		}
	}
	return false
}

// SetImmuableFlag writes key into the immutable config map, created when there is none.
func (conf *Config) SetImmuableFlag(key string, value interface{}) {
	flagMapMu.Lock()
	defer flagMapMu.Unlock()
	if conf.ImmuableFlagMap == nil {
		conf.ImmuableFlagMap = make(map[string]interface{})
	}
	conf.ImmuableFlagMap[key] = value
}

// DeleteImmuableFlag removes key from the immutable config map.
func (conf *Config) DeleteImmuableFlag(key string) {
	flagMapMu.Lock()
	defer flagMapMu.Unlock()
	delete(conf.ImmuableFlagMap, key)
}

// CopyImmuableFlags returns a copy of an immutable config map, to range over without the
// lock.
func CopyImmuableFlags(m map[string]interface{}) map[string]interface{} {
	return CopyDynamicFlags(m)
}

// configSecretSource reads a secret key's raw value from the config maps, the dynamic one
// first, then the pinned one, then the default.
func (conf *Config) configSecretSource(k string) (interface{}, bool) {
	if v, ok := conf.GetDynamicFlag(k); ok {
		return v, true
	}
	if v, ok := conf.GetImmuableFlag(k); ok {
		return v, true
	}
	v, ok := conf.DefaultFlagMap[k]
	return v, ok
}

// RebuildSecrets rebuilds Conf.Secrets for every SecretKeys key from the raw value source
// gives (a credential store chain, or the config maps): decrypted, its ciphertext kept as the
// cache's Crypted.
func (conf *Config) RebuildSecrets(source func(key string) (interface{}, bool)) {
	secrets := make(map[string]Secret, len(SecretKeys))
	for _, k := range SecretKeys {
		secrets[k] = Secret{}
	}

	for k := range secrets {
		origin_value, ok := source(k)
		if !ok || origin_value == nil {
			continue // no source holds it: an empty secret
		}
		var secret Secret
		secret.Value = fmt.Sprintf("%v", origin_value)

		/* Decrypt feature not managed within log modules config due to risk of credentials leak */
		if conf.LogSecrets {
			log.WithFields(log.Fields{"cluster": "none", "type": "log", "module": "config"}).Infof("DecryptSecretsFromConfig: %s", secret.Value)
		}

		// Seed the ciphertext cache from the loaded config value so the first
		// save reuses it instead of re-encrypting with a fresh IV.
		if strings.Contains(secret.Value, "hash_") {
			secret.Crypted = secret.Value
		}
		secret.Value = conf.DecryptSecretValue(k, secret.Value)
		//log.Printf("Decrypting secret variable %s=%s", k, secret.Value)
		secrets[k] = secret
	}
	// the secrets of the orchestrator block the config uses win over its own (orchestrator_block.go)
	for k, raw := range conf.orchestratorSecrets {
		if _, ok := secrets[k]; ok {
			secrets[k] = orchestratorSecret(conf, k, raw)
		}
	}
	// a cluster's own secret a block written before still holds (the SSH credential, #2657): only
	// when the cluster's chain has none, never over the cluster's own
	for k, raw := range conf.orchestratorDefaultSecrets {
		if cur, ok := secrets[k]; ok && cur.Value == "" {
			secrets[k] = orchestratorSecret(conf, k, raw)
		}
	}
	// a reload of this Config replaces its store under the lock (#2039). A copy (a
	// cluster's Config is a copy of the server's, made after its decrypt) shares the
	// pointer: it gets its own store, else every cluster would get the last one's secrets
	if conf.Secrets != nil && conf.Secrets.owner == conf {
		conf.Secrets.Replace(secrets)
	} else {
		s := NewSecrets(secrets)
		s.owner = conf
		conf.Secrets = s
	}
}

// DecryptSecretValue decrypts a secret payload while preserving composite
// credential structure such as "user:hash_..." and comma-separated lists.
func (conf *Config) DecryptSecretValue(key string, value string) string {
	lst_cred := strings.Split(value, ",")
	var tab_cred []string
	for _, cred := range lst_cred {
		if strings.Contains(cred, ":") {
			user, pass := misc.SplitPair(cred)
			tab_cred = append(tab_cred, user+":"+conf.GetDecryptedPassword(key, pass))
		} else {
			if len(cred) > 1 {
				tab_cred = append(tab_cred, conf.GetDecryptedPassword(key, cred))
			} else {
				// an unset credential is the normal case (a fresh install has most of them empty):
				// nothing to decrypt, a debug line only, never a warning at every start
				if conf.IsEligibleForPrinting(ConstLogModConfigLoad, LvlDbg) {
					log.WithFields(log.Fields{"cluster": "none", "type": "log", "module": "config"}).Debugf("Empty credential, nothing to decrypt for key: %s", key)
				}
			}
		}
	}
	return strings.Join(tab_cred, ",")
}

// EncryptSecretValue encrypts a secret payload while preserving composite
// credential structure ("user:hash_..." and comma-separated lists), mirroring
// DecryptSecretValue: only password parts are encrypted.
func (conf *Config) EncryptSecretValue(value string) string {
	var out []string
	for _, cred := range strings.Split(value, ",") {
		if strings.Contains(cred, ":") {
			user, pass := misc.SplitPair(cred)
			out = append(out, user+":"+conf.GetEncryptedString(pass))
		} else if cred != "" {
			out = append(out, conf.GetEncryptedString(cred))
		} else {
			out = append(out, cred)
		}
	}
	return strings.Join(out, ",")
}

// IsEncryptedSecretValue: v holds nothing in clear, every password part of it (a value,
// user:value, a comma-separated list, as EncryptSecretValue writes them) being a ciphertext
// (hash_...) or empty. A value saved before in one piece (hash_ of user:value) is one too. The
// parts are cut as EncryptSecretValue cuts them (a comma, then the first colon, misc.SplitPair),
// so the two agree on a password holding a colon. hash_ is the stored form's marker, not a
// proof: a clear password that itself starts with hash_ passes, as everywhere it is checked.
func IsEncryptedSecretValue(v string) bool {
	for _, cred := range strings.Split(v, ",") {
		pass := cred
		if !strings.HasPrefix(cred, "hash_") && strings.Contains(cred, ":") {
			_, pass, _ = strings.Cut(cred, ":")
		}
		if pass != "" && !strings.HasPrefix(pass, "hash_") {
			return false
		}
	}
	return true
}

// GetStableEncryptedValue returns a ciphertext for secret <key> that is
// STABLE across saves: the ciphertext loaded from the config file (or cached
// from a previous save) is reused as long as it still decrypts to the given
// plain value. A fresh encryption (fresh random IV) is produced only when the
// value actually changed. Without this, every periodic SaveConfig rewrote all
// secrets with new IVs, so saved files always differed, git config sync
// pushed on every cycle, and peer/standby nodes reloaded on every pull.
//
// ok is false when value cannot be kept encrypted: a part of it is in clear and there is no
// local key to encrypt it with (monitoring-key-path). The caller then leaves key out of what it
// writes and names it (WithheldSecrets): a secret is never saved in clear, the saved files and
// the event log go to the config repo (F9). An empty value is ("", true); a ciphertext this
// instance cannot decrypt (no key) is kept as it is.
func (conf *Config) GetStableEncryptedValue(key string, value string) (string, bool) {
	if value == "" {
		return "", true
	}
	sec, ok := conf.Secrets.Lookup(key)
	if ok && sec.Crypted != "" && IsEncryptedSecretValue(sec.Crypted) && conf.DecryptSecretValue(key, sec.Crypted) == value {
		return sec.Crypted, true
	}
	// Reuse the raw value the config was loaded with when it still encodes
	// the current value.
	dynamicRaw, inDynamic := conf.GetDynamicFlag(key)
	immuableRaw, inImmuable := conf.GetImmuableFlag(key)
	for _, m := range []struct {
		raw   interface{}
		found bool
	}{{dynamicRaw, inDynamic}, {immuableRaw, inImmuable}} {
		if raw, found := m.raw, m.found; found {
			s := fmt.Sprintf("%v", raw)
			if strings.Contains(s, "hash_") && IsEncryptedSecretValue(s) && conf.DecryptSecretValue(key, s) == value {
				if ok {
					sec.Crypted = s
					conf.Secrets.Set(key, sec)
				}
				return s, true
			}
		}
	}
	enc := conf.EncryptSecretValue(value)
	if !IsEncryptedSecretValue(enc) {
		// no key: EncryptSecretValue returned the clear value
		return "", false
	}
	if ok {
		sec.Crypted = enc
		conf.Secrets.Set(key, sec)
	}
	return enc, true
}

// encryptedTokenRe matches one encrypted value as GetEncryptedString writes it, anywhere
// in a string: "hash_" and the hex ciphertext. The ciphertext carries a 16-byte IV before
// the data, so a real token has at least 34 hex digits; shorter matches are not ours and
// are never handed to the decryptor (it panics on a short input).
var encryptedTokenRe = regexp.MustCompile(`hash_[0-9a-fA-F]{34,}`)

// HasEncryptedToken reports whether value holds an encrypted token, whole or embedded,
// as GetDecryptedEmbedded finds it.
func HasEncryptedToken(value string) bool {
	return encryptedTokenRe.MatchString(value)
}

// GetDecryptedEmbedded decrypts a value that IS an encrypted string, like
// GetDecryptedPassword, and also every encrypted token EMBEDDED in a longer value: a
// template renders {{app.db.password}} inside a connection string
// (postgres://user:hash_...@proxy:5432/db), and the whole-value decryption left the
// ciphertext in the application's DSN ("password authentication failed", Mattermost on
// pg-active-passive, 2026-10-07).
//
// The cipher is AES-CFB without authentication: any token of a valid length decrypts to
// SOMETHING, a foreign token cannot be told from ours, so the only guard is the length
// (a shorter or odd-length token is left as it is). A value that carries "hash_" plus 34
// hex digits is always treated as one of our secrets.
func (conf *Config) GetDecryptedEmbedded(key string, value string) string {
	if conf.SecretKey == nil || !strings.Contains(value, "hash_") {
		return value
	}
	return encryptedTokenRe.ReplaceAllStringFunc(value, func(tok string) string {
		hexPart := tok[len("hash_"):]
		if len(hexPart)%2 != 0 {
			return tok
		}
		p := crypto.Password{Key: conf.SecretKey, CipherText: hexPart}
		if err := p.Decrypt(); err != nil {
			return tok
		}
		return p.PlainText
	})
}

func (conf *Config) GetDecryptedPassword(key string, value string) string {

	if conf.SecretKey != nil && strings.HasPrefix(value, "hash_") {
		original := value
		value = strings.TrimPrefix(value, "hash_")
		p := crypto.Password{Key: conf.SecretKey}
		if conf.IsEligibleForPrinting(ConstLogModConfigLoad, LvlDbg) {
			log.WithFields(log.Fields{"cluster": "none", "type": "log", "module": "config"}).Debugf("GetDecryptedPassword: decrypting key `%s`: %s", key, value)
		}

		if value != "" {
			p.CipherText = value
			err := p.Decrypt()
			if err != nil {
				// Not a ciphertext (too short or not hex): keep the value as it was written.
				return original
			} else {
				value = p.PlainText
				return value
			}
		}
	}
	return value
}

// Reveal prints each configuration source file to w as it is written, every encrypted value
// (hash_, alone or inside a list such as user:hash_,user:hash_) in clear, so the operator reads
// the file and the key each secret belongs to. It writes to w only.
func (conf *Config) Reveal(w io.Writer, files []string) error {
	if conf.SecretKey == nil {
		conf.LoadEncrytionKey()
	}
	if conf.SecretKey == nil {
		return errors.New("no encryption key (monitoring-key-path): nothing can be decrypted")
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			fmt.Fprintf(w, "# ==== %s: %s\n", revealSafe(f), revealSafe(err.Error()))
			continue
		}
		fmt.Fprintf(w, "# ==== %s\n", revealSafe(f))
		for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
			fmt.Fprintln(w, revealSafe(conf.revealLine(line)))
		}
	}
	return nil
}

// revealLine decrypts every hash_ token of a line; a token that does not decrypt to printable text
// (another key, a corrupted value) is shown as <not decryptable with this key>, never as bytes. A
// heuristic only: AES-CFB has no integrity check, a short value decrypted with another key can come
// out printable by chance.
func (conf *Config) revealLine(line string) string {
	if conf.SecretKey == nil || !strings.Contains(line, "hash_") {
		return line
	}
	return encryptedTokenRe.ReplaceAllStringFunc(line, func(tok string) string {
		clear := conf.GetDecryptedEmbedded("", tok)
		if clear == tok {
			return tok // not a ciphertext: as written
		}
		for _, r := range clear {
			if r == utf8.RuneError || (r != '\t' && revealEscapes(r)) {
				return "<not decryptable with this key>"
			}
		}
		return clear
	})
}

// revealSafe escapes every control character but the tab (\xNN): the files decrypt prints, as
// root, are written by the daemon's own account (default.toml, the saved cluster files), and their
// content must never drive the operator's terminal.
func revealSafe(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\t' || !revealEscapes(r):
			b.WriteRune(r)
		case r < 0xa0:
			fmt.Fprintf(&b, "\\x%02x", r)
		default:
			fmt.Fprintf(&b, "\\u%04x", r)
		}
	}
	return b.String()
}

// revealEscapes: a character that would drive or mislead the terminal: C0 and C1 controls, DEL,
// and the zero-width and bidirectional controls (they reorder or hide what is shown). One rule for
// revealSafe (escape it) and revealLine (a decrypted value holding one is not trusted as clear).
func revealEscapes(r rune) bool {
	return r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == 0x061c ||
		(r >= 0x200b && r <= 0x200f) || r == 0x2028 || r == 0x2029 ||
		(r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) || r == 0xfeff
}

// RevealEffective prints, after the source files, the encrypted values of a cluster's effective
// configuration in clear: what the cluster runs with, environment variables and command-line flags
// included, which no file shows.
func (conf *Config) RevealEffective(w io.Writer, clusterName string) error {
	if conf.SecretKey == nil {
		conf.LoadEncrytionKey()
	}
	if conf.SecretKey == nil {
		return errors.New("no encryption key (monitoring-key-path) for cluster " + clusterName + ": nothing can be decrypted")
	}
	fmt.Fprintf(w, "# ==== effective encrypted values of cluster %s (files, environment, flags)\n", revealSafe(clusterName))
	val := reflect.ValueOf(conf).Elem()
	for i := 0; i < val.NumField(); i++ {
		field := val.Field(i)
		if field.Kind() != reflect.String || !strings.Contains(field.String(), "hash_") {
			continue
		}
		name := val.Type().Field(i).Name
		if tag := val.Type().Field(i).Tag.Get("mapstructure"); tag != "" {
			name = tag
		}
		fmt.Fprintf(w, "%s = %s\n", name, revealSafe(`"`+conf.revealLine(field.String())+`"`))
	}
	return nil
}

// RevealOutputDir is where the decrypt command of older releases wrote its output files
// (<cluster>.reveal): the only place RemoveRevealFiles looks.
const RevealOutputDir = "/etc/replication-manager"

// RemoveRevealFiles removes the output files the decrypt command of older releases left in dir:
// only *.reveal files whose content is that command's ("Key: <name>, Decrypted Value: ..."), never
// another file. It returns the paths removed and the errors met, never the content.
func RemoveRevealFiles(dir string) (removed []string, errs []error) {
	matches, err := filepath.Glob(filepath.Join(dir, "*.reveal"))
	if err != nil {
		return nil, []error{err}
	}
	for _, m := range matches {
		if fi, err := os.Lstat(m); err != nil || !fi.Mode().IsRegular() {
			continue
		}
		// O_NOFOLLOW|O_NONBLOCK and Fstat of what was opened: an entry swapped for a FIFO or a symlink
		// after the Lstat never blocks the start of the monitor (F2) and is never followed
		f, err := os.OpenFile(m, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			continue
		}
		if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
			f.Close()
			continue
		}
		head := make([]byte, 4096)
		n, rerr := f.Read(head)
		f.Close()
		h := string(head[:n])
		if i := strings.IndexByte(h, '\n'); i >= 0 {
			h = h[:i] // the first line: "Key: <field name>, Decrypted Value: ..."
		}
		if rerr != nil || !(strings.HasPrefix(h, "Key: ") && strings.Contains(h, ", Decrypted Value: ")) {
			continue // unreadable, empty, or not that command's output: left alone
		}
		if err := os.Remove(m); err != nil {
			errs = append(errs, err)
			continue
		}
		removed = append(removed, m)
	}
	return removed, errs
}

func (conf *Config) IsPath(str string) bool {

	if strings.Contains(str, "=") || strings.Contains(str, "+") {
		return false
	}
	// a URL (a webhook secret) is a value, never a Vault path
	if strings.Contains(str, "://") {
		return false
	}
	return strings.Contains(str, "/")
}

func (conf *Config) IsVaultUsed() bool {
	if conf.VaultServerAddr == "" {
		return false
	}
	return true
}

// IsMonitoringSecretVersioningEnabled reports whether secret_store.json
// records secret history. Local backup encryption turns it on: encrypted
// backups use the database root password, and its history is what keeps
// backups taken before a password change restorable.
func (conf *Config) IsMonitoringSecretVersioningEnabled() bool {
	if conf == nil {
		return false
	}

	return conf.MonitoringSecretVersioning || conf.BackupEncryption
}

// keyFallback is the alternative key location: <monitoring-confdir-extra>/.replication-manager.key,
// else ~/.config/replication-manager/.replication-manager.key.
func (conf *Config) keyFallback() (dir, path string) {
	dir = conf.ConfDirExtra
	if dir == "" {
		if homeDir, homeErr := os.UserHomeDir(); homeErr == nil {
			dir = filepath.Join(homeDir, ".config", "replication-manager")
		}
	}
	if dir != "" {
		path = filepath.Join(dir, ".replication-manager.key")
	}
	return dir, path
}

// FindExistingKey looks for the encryption key where GenerateKey would use it, without ever creating
// one: monitoring-key-path, else the alternative location, which then becomes monitoring-key-path.
// found is false when there is none (the decrypt command uses it alone: it never creates a key).
func (conf *Config) FindExistingKey(Logger *logrus.Logger) (found bool, err error) {
	statErr := error(nil)
	if _, err := os.Stat(conf.MonitoringKeyPath); err == nil {
		Logger.Debugf("Repman discovered that key is already generated. Using existing key.")
		return true, nil
	} else if !os.IsNotExist(err) {
		// not readable here (permissions): the alternative location may still hold the key
		statErr = err
	}
	if _, fallbackPath := conf.keyFallback(); fallbackPath != "" {
		Logger.Debugf("Key not found. Checking in extra path : %s", fallbackPath)
		if _, err := os.Stat(fallbackPath); err == nil {
			Logger.Debugf("Repman discovered key in alternative path. Using existing key on %s", fallbackPath)
			conf.MonitoringKeyPath = fallbackPath
			return true, nil
		}
	}
	if statErr != nil {
		Logger.Errorf("Error when checking key for encryption: %v", statErr)
	}
	return false, statErr
}

func (conf *Config) GenerateKey(Logger *logrus.Logger) error {
	found, err := conf.FindExistingKey(Logger)
	if err != nil {
		return err
	}
	if found {
		return nil
	}
	fallbackDir, fallbackPath := conf.keyFallback()

	Logger.Debugf("Key not found. Generating : %s", conf.MonitoringKeyPath)

	if err = misc.TryOpenFile(conf.MonitoringKeyPath, os.O_WRONLY|os.O_CREATE, 0600, true); err != nil && conf.WithEmbed == "OFF" {
		if fallbackPath == "" {
			Logger.Errorf("File %s is not accessible and no fallback path is available", conf.MonitoringKeyPath)
			return err
		}

		Logger.Debugf("File %s is not accessible. Try using alternative path: %s", conf.MonitoringKeyPath, fallbackPath)

		_, err := os.Stat(fallbackPath)
		if err == nil {
			Logger.Infof("Repman discovered key in alternative path. Using existing key on %s", fallbackPath)
			conf.MonitoringKeyPath = fallbackPath
			return nil
		}

		_, err = os.Stat(fallbackDir)
		if err != nil {
			if !os.IsNotExist(err) {
				Logger.Errorf("Can't access %s : %v", fallbackDir, err)
				return err
			}
			err = os.MkdirAll(fallbackDir, 0755)
			if err != nil {
				Logger.Errorf("Can't create directory %s : %v", fallbackDir, err)
				return err
			}
		}

		if err := misc.TryOpenFile(fallbackPath, os.O_WRONLY|os.O_CREATE, 0600, true); err != nil {
			Logger.Errorf("Can't write keys in %s : %v", fallbackDir, err)
			return err
		}

		// New path is writable
		conf.MonitoringKeyPath = fallbackPath
		Logger.Debugf("Path writable. Flag 'monitoring-key-path' set to: %s.", fallbackPath)
		Logger.Debugf("Generating key on: %s", conf.MonitoringKeyPath)
	}

	p := crypto.Password{}
	p.Key, err = crypto.Keygen()
	if err != nil {
		Logger.Errorf("Error when generating key for encryption: %v", err)
		return err
	}
	err = crypto.WriteKey(p.Key, conf.MonitoringKeyPath, false)
	if err != nil {
		Logger.Errorf("Error when writing key for encryption: %v", err)
		return err
	}

	return nil
}

func (conf *Config) LoadEncrytionKey() ([]byte, error) {
	sec, err := crypto.ReadKey(conf.MonitoringKeyPath)
	if err != nil {
		conf.SecretKey = nil
	}
	// kept as it was: a key file read with an error (an empty file, a directory) leaves a key of
	// zeros, which still reads the values it encrypted; it never encrypts a new one (isZeroKey)
	conf.SecretKey = sec
	return conf.SecretKey, err
}

func (conf *Config) WriteKeyToWorkingDir() (string, error) {
	paths := strings.Split(conf.MonitoringKeyPath, "/")
	filename := paths[len(paths)-1]
	return filename, crypto.WriteKey(conf.SecretKey, conf.WorkingDir+"/"+filename, conf.MonitoringKeyPathGitOverwrite)
}

func (conf *Config) GetEncryptedString(str string) string {
	p := crypto.Password{PlainText: str}

	if conf.SecretKey == nil {
		conf.LoadEncrytionKey()
	}

	// a key of zeros (an empty key file, a directory) is a known key, never used to encrypt: the
	// value comes back as it is and the savers leave it out (IsEncryptedSecretValue), as without a key
	if conf.SecretKey != nil && !isZeroKey(conf.SecretKey) {
		p.Key = conf.SecretKey
		p.Encrypt()
		return "hash_" + p.CipherText
	}
	return str
}

func (conf *Config) GetDecryptedValue(key string) string {
	return conf.Secrets.Get(key).Value
}

func (conf *Config) PrintSecret(value string) string {
	return masker.String(masker.MAddress, value)
}

// gitNetworkTimeout bounds every go-git network operation: without it a hung
// remote holds the git mutex forever and freezes config saves.
const gitNetworkTimeout = 120 * time.Second

// FetchRemoteRootFiles fetches origin on the git repo at dir (bounded by
// gitNetworkTimeout) and returns the contents of repo-root files whose name
// matches prefix+suffix, read directly from the fetched remote-tracking ref.
// The working tree is never touched — no checkout, no merge, no conflicts —
// which is what makes it safe to run on a repo whose working tree is also
// written locally (config saves, event logs). Used to read peer
// event-changed.<id>.log files (doc/implementation/config/CONFIG_EVENT_LOG.md).
func (conf *Config) FetchRemoteRootFiles(dir string, user string, tok string, prefix string, suffix string) (map[string][]byte, error) {
	r, err := git.PlainOpen(dir)
	if err != nil {
		return nil, err
	}
	auth := &git_https.BasicAuth{
		Username: user,
		Password: tok,
	}
	ctx, cancel := context.WithTimeout(context.Background(), gitNetworkTimeout)
	defer cancel()
	err = r.FetchContext(ctx, &git.FetchOptions{RemoteName: "origin", Auth: auth, Force: true})
	if err != nil && err != git.NoErrAlreadyUpToDate {
		return nil, err
	}
	head, err := r.Head()
	if err != nil {
		return nil, err
	}
	ref, err := r.Reference(plumbing.NewRemoteReferenceName("origin", head.Name().Short()), true)
	if err != nil {
		return nil, err
	}
	commit, err := r.CommitObject(ref.Hash())
	if err != nil {
		return nil, err
	}
	tree, err := commit.Tree()
	if err != nil {
		return nil, err
	}
	out := make(map[string][]byte)
	for _, e := range tree.Entries {
		if !strings.HasPrefix(e.Name, prefix) || !strings.HasSuffix(e.Name, suffix) {
			continue
		}
		f, ferr := tree.File(e.Name)
		if ferr != nil {
			continue
		}
		c, cerr := f.Contents()
		if cerr != nil {
			continue
		}
		out[e.Name] = []byte(c)
	}
	return out, nil
}

// PullConfigFromGit pulls origin into the existing clone at dir (bounded by gitNetworkTimeout).
// An up-to-date clone or an empty remote is no error: nil means the clone holds the remote's
// head. A repository the server does not know asks for the GitLab projects (CreateGitlabProjects),
// as the clone does. Every other error is returned as go-git gives it, for the caller to classify
// (the -pull repair, config/manager/pull_repair.go).
func (conf *Config) PullConfigFromGit(user string, tok string, dir string) error {
	auth := &git_https.BasicAuth{
		Username: user, // yes, this can be anything except an empty string
		Password: tok,
	}
	r, err := git.PlainOpen(dir)
	if err != nil {
		if conf.IsEligibleForPrinting(ConstLogModGit, LvlErr) {
			log.Errorf("Git error : cannot PlainOpen : %s", err)
		}
		return err
	}
	w, err := r.Worktree()
	if err != nil {
		if conf.IsEligibleForPrinting(ConstLogModGit, LvlErr) {
			log.Errorf("Git error : cannot Worktree : %s", err)
		}
		return err
	}
	// Bounded: go-git has no default network timeout and a hung pull
	// holds the git mutex forever, freezing config saves and the main loop.
	ctx, cancel := context.WithTimeout(context.Background(), gitNetworkTimeout)
	defer cancel()
	err = w.PullContext(ctx, &git.PullOptions{
		RemoteName:   "origin",
		Auth:         auth,
		SingleBranch: true,
		Force:        true,
	})
	if err == nil || errors.Is(err, git.NoErrAlreadyUpToDate) || errors.Is(err, transport.ErrEmptyRemoteRepository) {
		return nil
	}
	if errors.Is(err, transport.ErrRepositoryNotFound) {
		conf.CreateGitlabProjects()
	} else if conf.IsEligibleForPrinting(ConstLogModGit, LvlErr) {
		log.Errorf("Git error : cannot Pull : %s", err)
	}
	return err
}

func (conf *Config) CloneConfigFromGit(url string, user string, tok string, dir string) error {
	var err error

	auth := &git_https.BasicAuth{
		Username: user, // yes, this can be anything except an empty string
		Password: tok,
	}

	if conf.IsEligibleForPrinting(ConstLogModGit, LvlDbg) {
		log.Printf("Clone from git : url %s, tok %s, dir %s\n", url, conf.PrintSecret(tok), dir)
	}

	path := dir
	if _, err = os.Stat(path + "/.git"); err == nil {
		err = conf.PullConfigFromGit(user, tok, path)
	} else {
		// Clone the given repository to the given directory
		//git_ex.Info("git clone %s %s --recursive", url, path)

		ctx, cancel := context.WithTimeout(context.Background(), gitNetworkTimeout)
		defer cancel()
		// No submodule inline: a -pull repository links its plugin data as submodules (Vigie's
		// model and index, hundreds of MB); replication-manager fetches them apart, bounded, after
		// the pull (server/server_pull_data.go), so they never hold the pull nor its timeout.
		_, err = git.PlainCloneContext(ctx, path, false, &git.CloneOptions{
			URL:               url,
			RecurseSubmodules: git.NoRecurseSubmodules,
			Auth:              auth,
			Depth:             1,
		})

		if err != nil {
			if err == transport.ErrRepositoryNotFound {
				conf.CreateGitlabProjects()
			}
			if conf.IsEligibleForPrinting(ConstLogModGit, LvlDbg) {
				log.Errorf("Git error : cannot Clone %s repository : %s", url, err)
			}
		}
	}

	return err
}

// DEAD CODE — no callers. Superseded by ConfigManager.PushConfigToGit
// (config/manager/manager.go), the only live push path (queue-driven, git-locked,
// with the shouldStageAgents throttle). This copy stages agents.json unthrottled
// and must not be reintroduced. Kept for reference only; safe to delete.
func (conf *Config) PushConfigToGit(url string, tok string, user string, dir string, clusterList []string) error {

	if conf.IsEligibleForPrinting(ConstLogModGit, LvlDbg) {
		log.Debugf("Push to git : tok %s, dir %s, user %s, clustersList : %v\n", conf.PrintSecret(tok), dir, user, clusterList)
	}
	auth := &git_https.BasicAuth{
		Username: user, // yes, this can be anything except an empty string
		Password: tok,
	}
	path := dir

	// Bounded like CloneConfigFromGit: go-git has no default network timeout
	// and the push worker holds the git mutex — a hang here freezes saves.
	ctx, cancel := context.WithTimeout(context.Background(), gitNetworkTimeout)
	defer cancel()

	var r *git.Repository
	if _, err := os.Stat(path + "/.git"); os.IsNotExist(err) {
		r, err = git.PlainCloneContext(ctx, path, false, &git.CloneOptions{
			URL:               url,
			RecurseSubmodules: git.DefaultSubmoduleRecursionDepth,
			Auth:              auth,
		})
		if err != nil {
			if err == transport.ErrRepositoryNotFound {
				conf.CreateGitlabProjects()
				r, err = git.PlainCloneContext(ctx, path, false, &git.CloneOptions{
					URL:               url,
					RecurseSubmodules: git.DefaultSubmoduleRecursionDepth,
					Auth:              auth,
				})
				if err != nil {
					log.Errorf("Git error : cannot Clone %s repository : %s", url, err)
					return err
				}
			} else {
				if conf.IsEligibleForPrinting(ConstLogModGit, LvlDbg) {
					log.Errorf("Git error : cannot Clone %s repository : %s", url, err)
				}
				return err
			}
		}

		w, err := r.Worktree()
		if err != nil {
			if conf.IsEligibleForPrinting(ConstLogModGit, LvlErr) {
				log.Errorf("Git error : cannot Worktree : %s", err)
			}
			return err
		}

		// checkout and keep files
		w.Checkout(&git.CheckoutOptions{Keep: true})
	} else {
		r, err = git.PlainOpen(path)
		if err != nil {
			if conf.IsEligibleForPrinting(ConstLogModGit, LvlErr) {
				log.Errorf("Git error : cannot PlainOpen : %s", err)
			}
			return err
		}
	}

	w, err := r.Worktree()
	if err != nil {
		if conf.IsEligibleForPrinting(ConstLogModGit, LvlErr) {
			log.Errorf("Git error : cannot Worktree : %s", err)
		}
		return err
	}

	if len(clusterList) != 0 {
		for _, name := range clusterList {
			// Adds the new file to the staging area.
			err = w.AddGlob(name + "/*.toml")
			if err != nil {
				if conf.IsEligibleForPrinting(ConstLogModGit, LvlErr) {
					log.Errorf("Git error : cannot Add %s : %s", name+"/*.toml", err)
				}
			}

			if _, err := os.Stat(conf.WorkingDir + "/" + name + "/agents.json"); !os.IsNotExist(err) {
				_, err = w.Add(name + "/agents.json")
				if err != nil {
					if conf.IsEligibleForPrinting(ConstLogModGit, LvlErr) {
						log.Errorf("Git error : cannot Add %s : %s", name+"/agents.json", err)
					}
				}
				_, err = w.Add(name + "/queryrules.json")
				if err != nil {
					if conf.IsEligibleForPrinting(ConstLogModGit, LvlErr) {
						log.Errorf("Git error : cannot Add %s : %s", name+"/queryrules.json", err)
					}
				}
			}
			// the versions of the secrets, encrypted (#2227)
			if _, err := os.Stat(conf.WorkingDir + "/" + name + "/secret_store.json"); err == nil {
				if _, err := w.Add(name + "/secret_store.json"); err != nil && conf.IsEligibleForPrinting(ConstLogModGit, LvlErr) {
					log.Errorf("Git error : cannot Add %s : %s", name+"/secret_store.json", err)
				}
			}
		}
	}

	// Stage this instance's config event log: peers replicate config changes
	// by replaying it (doc/implementation/config/CONFIG_EVENT_LOG.md) — an
	// unstaged log means events never leave this node. This is the push
	// implementation the ConfigManager queue actually uses; the legacy
	// server-side PushConfigToGit stages it too.
	if entries, rerr := os.ReadDir(conf.WorkingDir); rerr == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasPrefix(e.Name(), "event-changed.") || !strings.HasSuffix(e.Name(), ".log") {
				continue
			}
			if _, aerr := w.Add(e.Name()); aerr != nil {
				if conf.IsEligibleForPrinting(ConstLogModGit, LvlErr) {
					log.Errorf("Git error : cannot Add %s : %s", e.Name(), aerr)
				}
			}
		}
	}

	// cloud18.toml will be in pull repo
	// if _, err := os.Stat(conf.WorkingDir + "/.pull/cloud18.toml"); !os.IsNotExist(err) {
	// 	_, err = w.Add("cloud18.toml")
	// 	if err != nil {
	// 		if conf.IsEligibleForPrinting(ConstLogModGit, LvlErr) {
	// 			log.Errorf("Git error : cannot Add cloud18.toml : %s", err)
	// 		}
	// 	}
	// }

	if _, err := os.Stat(conf.WorkingDir + "/default.toml"); !os.IsNotExist(err) {
		_, err = w.Add("default.toml")
		if err != nil {
			if conf.IsEligibleForPrinting(ConstLogModGit, LvlErr) {
				log.Errorf("Git error : cannot Add default.toml : %s", err)
			}
		}
	}

	msg := "Update file"

	_, err = w.Commit(msg, &git.CommitOptions{
		Author: &git_obj.Signature{
			Name: "Replication-manager",
			When: time.Now(),
		},
		All: true,
	})

	if err != nil {
		log.Errorf("Git error : cannot Commit : %s", err)
		return err
	}

	err = w.PullContext(ctx, &git.PullOptions{
		RemoteName: "origin",
		Auth:       auth,
		RemoteURL:  url,
		Force:      true,
	})

	if err != nil && fmt.Sprintf("%v", err) != "already up-to-date" && err != transport.ErrEmptyRemoteRepository {
		log.Errorf("Git error : cannot Pull %s repository : %s", url, err)
	}

	// push using default options
	err = r.PushContext(ctx, &git.PushOptions{Auth: auth, RemoteURL: url})
	if err != nil {
		log.Errorf("Git error : cannot Push : %s", err)
	}

	return err
}

// ForcePullFromRepo brings a read-only clone back on its remote whatever happened to the history:
// it fetches origin (bounded by gitNetworkTimeout, forced, shallow) and hard resets the current
// branch and the working tree to the remote branch. It is the repair of a pull refused because the
// remote history was rewritten (non-fast-forward, an orphan commit pushed with force): no reclone.
// Every error is returned; files the repository does not track are left in place.
func ForcePullFromRepo(r *git.Repository, url string, auth *git_https.BasicAuth) error {
	ctx, cancel := context.WithTimeout(context.Background(), gitNetworkTimeout)
	defer cancel()
	err := r.FetchContext(ctx, &git.FetchOptions{
		RemoteName: "origin",
		Auth:       auth,
		RemoteURL:  url,
		Force:      true,
		Depth:      1,
	})
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return fmt.Errorf("cannot fetch from repository %s: %w", url, err)
	}
	localRef, err := r.Head()
	if err != nil {
		return fmt.Errorf("cannot get local HEAD reference: %w", err)
	}
	remoteRef, err := r.Reference(plumbing.NewRemoteReferenceName("origin", localRef.Name().Short()), true)
	if err != nil {
		return fmt.Errorf("cannot get remote reference: %w", err)
	}
	w, err := r.Worktree()
	if err != nil {
		return fmt.Errorf("cannot open the working tree: %w", err)
	}
	return ResetTrackedFiles(r, w, remoteRef.Hash())
}

// ResetTrackedFiles hard resets the branch, the index and the working tree to commit, on the files
// the commit or the current index track only: a plain go-git hard reset also deletes every file the
// index does not track (data applied next to the clone, a file the old clone never had), which a
// clone or a pull never does.
func ResetTrackedFiles(r *git.Repository, w *git.Worktree, commit plumbing.Hash) error {
	c, err := r.CommitObject(commit)
	if err != nil {
		return fmt.Errorf("cannot read commit %s: %w", commit, err)
	}
	tree, err := c.Tree()
	if err != nil {
		return fmt.Errorf("cannot read the tree of %s: %w", commit, err)
	}
	seen := map[string]bool{}
	var files []string
	add := func(name string) {
		if !seen[name] {
			seen[name] = true
			files = append(files, name)
		}
	}
	walker := git_obj.NewTreeWalker(tree, true, nil)
	defer walker.Close()
	for {
		name, entry, werr := walker.Next()
		if werr == io.EOF {
			break
		}
		if werr != nil {
			return fmt.Errorf("cannot walk the tree of %s: %w", commit, werr)
		}
		if entry.Mode != filemode.Dir {
			add(name)
		}
	}
	if idx, ierr := r.Storer.Index(); ierr == nil {
		for _, e := range idx.Entries {
			add(e.Name) // a file the remote removed is removed here too
		}
	}
	if len(files) == 0 {
		// an empty tree and an empty index: nothing to check out (no Files would mean every file)
		return w.Reset(&git.ResetOptions{Commit: commit, Mode: git.SoftReset})
	}
	if err := w.Reset(&git.ResetOptions{Commit: commit, Mode: git.HardReset, Files: files}); err != nil {
		return fmt.Errorf("cannot reset to %s: %w", commit, err)
	}
	return nil
}

/*
	func (conf *Config) PullByGitCli() {
		// Store the initial directory path
		initialDir, err := os.Getwd()
		if err != nil {
			fmt.Println("Failed to get current directory:", err)
			return
		}
		// Change to the desired Git repository directory
		repoDir := conf.WorkingDir
		if err := os.Chdir(repoDir); err != nil {
			log.Errorf("Failed to change directory:", err)
			return
		}

		// Execute "git pull" command
		cmd := exec.Command("git", "pull", "-f")
		output, err := cmd.CombinedOutput()
		if err != nil {
			log.Errorf("Failed to execute 'git pull' command:", err)
			return
		}

		log.Infof("Git pull output:", string(output))

		log.Infof("Merge accepted successfully. %s", output)

		// Change back to the initial directory
		if err := os.Chdir(initialDir); err != nil {
			fmt.Println("Failed to change back to initial directory:", err)
			return
		}
	}
*/
func GetBackupBinlogType() map[string]bool {
	return map[string]bool{
		ConstBackupBinlogTypeMysqlbinlog: true,
		ConstBackupBinlogTypeSSH:         true,
		ConstBackupBinlogTypeScript:      true,
	}
}

func GetBinlogParseMode() map[string]bool {
	return map[string]bool{
		ConstBackupBinlogTypeMysqlbinlog: true,
		ConstBackupBinlogTypeGoMySQL:     true,
	}
}

func GetBackupPhysicalType() map[string]bool {
	return map[string]bool{
		ConstBackupPhysicalTypeXtrabackup:  true,
		ConstBackupPhysicalTypeMariaBackup: true,
	}
}

func GetBackupLogicalType() map[string]bool {
	return map[string]bool{
		ConstBackupLogicalTypeMysqldump: true,
		ConstBackupLogicalTypeMydumper:  true,
		ConstBackupLogicalTypeRiver:     false,
		ConstBackupLogicalTypeDumpling:  false,
	}
}

func (conf *Config) GetOrchestratorsProv() []ConfigVariableType {

	list := []ConfigVariableType{
		ConfigVariableType{
			Id:        1,
			Name:      ConstOrchestratorOpenSVC,
			Available: strings.Contains(conf.ProvOrchestratorEnable, ConstOrchestratorOpenSVC),
			Label:     "",
		},
		ConfigVariableType{
			Id:        2,
			Name:      ConstOrchestratorKubernetes,
			Available: strings.Contains(conf.ProvOrchestratorEnable, ConstOrchestratorKubernetes),
			Label:     "",
		},
		ConfigVariableType{
			Id:        3,
			Name:      ConstOrchestratorSlapOS,
			Available: strings.Contains(conf.ProvOrchestratorEnable, ConstOrchestratorSlapOS),
			Label:     "",
		},
		ConfigVariableType{
			Id:        4,
			Name:      ConstOrchestratorLocalhost,
			Available: strings.Contains(conf.ProvOrchestratorEnable, ConstOrchestratorLocalhost),
			Label:     "",
		},
		ConfigVariableType{
			Id:        5,
			Name:      ConstOrchestratorOnPremise,
			Available: strings.Contains(conf.ProvOrchestratorEnable, ConstOrchestratorOnPremise),
			Label:     "",
		},
		ConfigVariableType{
			Id:        6,
			Name:      ConstOrchestratorProxmox,
			Available: strings.Contains(conf.ProvOrchestratorEnable, ConstOrchestratorProxmox),
			Label:     "",
		},
		ConfigVariableType{
			Id:        7,
			Name:      ConstOrchestratorScript,
			Available: strings.Contains(conf.ProvOrchestratorEnable, ConstOrchestratorScript),
			Label:     "",
		},
	}
	// the [orchestrator.<name>] blocks, beside the types (ORCHESTRATOR_INTERFACE.md 3.2): the
	// admin declared them, so they are offered; Label is the block's type
	blocks := conf.OrchestratorBlocks()
	names := make([]string, 0, len(blocks))
	for name := range blocks {
		names = append(names, name)
	}
	sort.Strings(names)
	for i, name := range names {
		if IsOrchestratorType(name) {
			continue // a type's own entry (#2657): the type's row above is the choice
		}
		list = append(list, ConfigVariableType{Id: 100 + i, Name: name, Available: true, Label: blocks[name].Type})
	}
	return list
}

func GetMonitorType() map[string]string {

	return map[string]string{
		"mariadb":    "database",
		"mysql":      "database",
		"percona":    "database",
		"postgresql": "database",
		"maxscale":   "proxy",
		"proxysql":   "proxy",
		"shardproxy": "proxy",
		"haproxy":    "proxy",
		"myproxy":    "proxy",
		"extproxy":   "proxy",
		"sphinx":     "proxy",
		"app":        "app",
	}
}

func GetDiskType() map[string]string {

	return map[string]string{
		"loopback":  "loopback",
		"physical":  "physical",
		"pool":      "pool",
		"directory": "directory",
		"volume":    "volume",
	}
}

func GetFSType() map[string]bool {

	return map[string]bool{
		"ext4": true,
		"zfs":  true,
		"xfs":  true,
		"aufs": true,
		"nfs":  false,
	}
}

// GetSysbenchTests are the sysbench tests a benchmark accepts: the built-in tests of sysbench
// 1.0 and 1.1 that run on tables (bulk_insert has its own and is left out), and tpcc (#2239).
func GetSysbenchTests() map[string]bool {
	return map[string]bool{
		"oltp_read_write":       true,
		"oltp_read_only":        true,
		"oltp_write_only":       true,
		"oltp_point_select":     true,
		"oltp_insert":           true,
		"oltp_delete":           true,
		"oltp_update_non_index": true,
		"oltp_update_index":     true,
		"select_random_points":  true,
		"select_random_ranges":  true,
		"tpcc":                  true,
	}
}

func GetVMType() map[string]bool {

	return map[string]bool{
		"package": false,
		"docker":  true,
		"podman":  true,
		"oci":     true,
		"kvm":     false,
		"zone":    false,
		"lxc":     false,
	}
}

func GetPoolType() map[string]bool {

	return map[string]bool{
		"none":  true,
		"zpool": true,
		"lvm":   true,
	}
}

func GetSSLMode() map[string]bool {
	return map[string]bool{
		"DISABLED":        true,
		"PREFERRED":       true,
		"REQUIRED":        true,
		"VERIFY_CA":       true,
		"VERIFY_IDENTITY": true,
	}
}

func GetTopologyType() map[string]string {
	return map[string]string{
		TopoMasterSlave:         TopoMasterSlave,
		TopoBinlogServer:        TopoBinlogServer,
		TopoMultiTierSlave:      TopoMultiTierSlave,
		TopoMultiMaster:         TopoMultiMaster,
		TopoMultiMasterRing:     TopoMultiMasterRing,
		TopoMultiMasterWsrep:    TopoMultiMasterWsrep,
		TopoMultiMasterGrouprep: TopoMultiMasterGrouprep,
		TopoMasterSlavePgLog:    TopoMasterSlavePgLog,
		TopoMasterSlavePgStream: TopoMasterSlavePgStream,
		TopoActivePassive:       TopoActivePassive,
		TopoColumnstore:         TopoColumnstore,
		TopoUnknown:             TopoUnknown,
	}
}

func (conf *Config) GetMemoryPctShared() (map[string]int, error) {
	engines := make(map[string]int)
	tblengine := strings.Split(conf.ProvMemSharedPct, ",")
	for _, engine := range tblengine {
		keyval := strings.Split(engine, ":")
		val, err := strconv.Atoi(keyval[1])

		if err != nil {
			return engines, err
		}
		//		log.Printf("%s", keyval[1])
		engines[keyval[0]] = val
	}
	return engines, nil
}

func (conf *Config) GetMemoryPctThreaded() (map[string]int, error) {
	engines := make(map[string]int)
	tblengine := strings.Split(conf.ProvMemThreadedPct, ",")
	for _, engine := range tblengine {
		keyval := strings.Split(engine, ":")
		val, err := strconv.Atoi(keyval[1])
		if err != nil {
			return engines, err
		}
		engines[keyval[0]] = val
	}
	return engines, nil
}

func (conf *Config) GetDockerRepos(file string, is_not_embed bool) ([]DockerRepo, error) {
	var repos DockerRepos
	var byteValue []byte

	// Check PluginDataDir first (BO push takes priority)
	pluginDataFile := filepath.Join(conf.ShareDir, "plugins", "data", "repos.json")
	if data, err := os.ReadFile(pluginDataFile); err == nil && len(data) > 0 {
		byteValue = data
	} else if is_not_embed {
		jsonFile, err := os.Open(file)
		if err != nil {
			return repos.Repos, err
		}

		defer jsonFile.Close()
		byteValue, _ = io.ReadAll(jsonFile)
	} else {
		byteValue, _ = share.EmbededDbModuleFS.ReadFile("repo/repos.json")
	}

	err := json.Unmarshal([]byte(byteValue), &repos)
	if err != nil {
		return repos.Repos, err
	}

	// Sort tags by semantic version descending so the GUI shows newest first.
	// Tags like "11.8.6" sort before "11.8.5"; non-numeric tags ("latest", "noble") go last.
	for i := range repos.Repos {
		sortDockerTagsDesc(repos.Repos[i].Tags.Results)
	}

	return repos.Repos, nil
}

type Tarball struct {
	Name            string `json:"name"`
	Checksum        string `json:"checksum,omitempty"`
	OperatingSystem string `json:"OS"`
	Url             string `json:"url"`
	Flavor          string `json:"flavor"`
	Minimal         bool   `json:"minimal"`
	Size            int64  `json:"size"`
	ShortVersion    string `json:"short_version"`
	Version         string `json:"version"`
	UpdatedBy       string `json:"updated_by,omitempty"`
	Notes           string `json:"notes,omitempty"`
	DateAdded       string `json:"date_added,omitempty"`
}

type Tarballs struct {
	Tarballs []Tarball `json:"tarballs"`
}

func (conf *Config) GetTarballs(is_not_embed bool) ([]Tarball, error) {

	var tarballs Tarballs
	var byteValue []byte
	if is_not_embed {

		file := conf.ShareDir + "/repo/tarballs.json"
		log.WithFields(log.Fields{"cluster": "none", "type": "log", "module": "config"}).Infof("GetTarballs1 file value : %s ", file)
		jsonFile, err := os.Open(file)
		if err != nil {
			return tarballs.Tarballs, err
		}

		defer jsonFile.Close()
		byteValue, _ = io.ReadAll(jsonFile)
	} else {
		jsonFile, err := share.EmbededDbModuleFS.Open("repo/tarballs.json")
		if err != nil {
			return tarballs.Tarballs, err
		}
		byteValue, _ = io.ReadAll(jsonFile)
	}
	//byteValue, _ := io.ReadAll(jsonFile)

	err := json.Unmarshal([]byte(byteValue), &tarballs)
	if err != nil {
		return tarballs.Tarballs, err
	}

	return tarballs.Tarballs, nil
}

func (conf *Config) GetTarballUrl(name string) (string, error) {

	tarballs, _ := conf.GetTarballs(true)
	for _, tarball := range tarballs {
		if tarball.Name == name {
			return tarball.Url, nil
		}
	}
	return "", errors.New("tarball not found in collection")
}

func (conf Config) PrintConf() {
	values := reflect.ValueOf(conf)
	types := values.Type()
	log.Printf("PRINT CONF")
	for i := 0; i < values.NumField(); i++ {

		if types.Field(i).Type.String() == "string" {
			fmt.Printf("%s : %s (string)\n", types.Field(i).Name, values.Field(i).String())
		}
		if types.Field(i).Type.String() == "bool" {
			fmt.Printf("%s : %s (bool)\n", types.Field(i).Name, values.Field(i).String())
		}
		if types.Field(i).Type.String() == "int" || types.Field(i).Type.String() == "uint64" || types.Field(i).Type.String() == "int64" {
			fmt.Printf("%s : %s (int)\n", types.Field(i).Name, values.Field(i).String())
		}

	}
}

func (conf Config) MergeConfig(path string, name string, ImmMap map[string]interface{}, DefMap map[string]interface{}, confPath string) error {
	dynRead := viper.GetViper()
	viper.SetConfigName("overwrite")
	dynRead.SetConfigType("toml")

	dynMap := make(map[string]interface{})

	dirPath := path + "/" + name
	if strings.ToLower(name) == "default" {
		dirPath = path
	}

	if _, err := os.Stat(dirPath + "/overwrite.toml"); os.IsNotExist(err) {
		log.WithFields(log.Fields{"cluster": "none", "type": "log", "module": "config"}).Infof("No monitoring saved config found %s", dirPath+"/overwrite.toml")
		return err
	} else {
		log.WithFields(log.Fields{"cluster": "none", "type": "log", "module": "config"}).Infof("Parsing saved config from working directory %s", dirPath+"/overwrite.toml")
		dynRead.AddConfigPath(dirPath)
		err := dynRead.ReadInConfig()
		if err != nil {
			fmt.Printf("Could not read in config %s: %s", dirPath+"/overwrite.toml", err)
		}

		dynSub := dynRead.Sub("overwrite-" + name)
		if dynSub != nil {
			for _, f := range dynSub.AllKeys() {
				v := dynSub.Get(f)
				_, ok := ImmMap[f]
				if ok && v != nil && v != ImmMap[f] {
					_, ok := DefMap[f]
					if ok && v != DefMap[f] {
						dynMap[f] = dynSub.Get(f)
					}
					if !ok {
						dynMap[f] = dynSub.Get(f)
					}
				}
			}
		}
	}
	//fmt.Printf("%v\n", DefMap)
	//fmt.Printf("%v\n", dynMap)
	//fmt.Printf("%v\n", ImmMap)
	conf.WriteMergeConfig(confPath, dynMap)
	return nil
}

func (conf Config) WriteMergeConfig(confPath string, dynMap map[string]interface{}) error {
	input, err := os.ReadFile(confPath)
	if err != nil {
		fmt.Printf("Cannot read config file %s : %s", confPath, err)
		return err
	}

	lines := strings.Split(string(input), "\n")

	for i, line := range lines {
		for k, v := range dynMap {
			tmp := strings.Split(line, "=")
			tmp[0] = strings.ReplaceAll(tmp[0], " ", "")
			if tmp[0] == k {
				//fmt.Printf("Write Merge Conf : line %s, k %s, v %v\n", line, k, v)
				switch v.(type) {
				case string:
					lines[i] = k + " = " + fmt.Sprintf("\"%v\"", v)
				default:
					lines[i] = k + " = " + fmt.Sprintf("%v", v)
				}

			}
		}

	}
	output := strings.Join(lines, "\n")
	err = os.WriteFile(confPath, []byte(output), 0644)
	if err != nil {
		fmt.Printf("Cannot write config file %s : %s", confPath, err)
		return err
	}
	return nil
}

type ConfigAttr struct {
	Key   string
	Toml  string
	Type  string
	Value any
}

func (conf *Config) GetConfigurationByScope(scope string) map[string]ConfigAttr {
	var attrs map[string]ConfigAttr = make(map[string]ConfigAttr)

	to := reflect.TypeOf(conf)
	vo := reflect.ValueOf(conf)
	for i := 0; i < to.NumField(); i++ {
		f := to.Field(i)
		v := vo.Field(i).Interface()
		if f.Tag.Get("scope") == "server" {
			attrs[f.Name] = ConfigAttr{
				Key:   f.Name,
				Toml:  f.Tag.Get("toml"),
				Type:  f.Type.Name(),
				Value: v,
			}
		}
	}

	return attrs
}

func GetScope(conf Config, toml string) (string, bool) {
	to := reflect.TypeOf(conf)
	for i := 0; i < to.NumField(); i++ {
		f := to.Field(i)
		if f.Tag.Get("toml") == toml {
			return f.Tag.Get("scope"), true
		}
	}

	return "", false
}

func GetParamsByScope(scopeFilter string) map[string]bool {
	conf := Config{}
	to := reflect.TypeOf(conf)
	var params map[string]bool = make(map[string]bool)

	for i := 0; i < to.NumField(); i++ {
		f := to.Field(i)
		if f.Tag.Get("scope") == scopeFilter {
			params[f.Tag.Get("toml")] = true
		}
	}

	return params
}

func IsScope(toml string, scope string) bool {
	tconfig := Config{}
	if tscope, ok := GetScope(tconfig, toml); ok {
		return tscope == scope
	}
	return false
}

func (conf *Config) ReadCloud18Config(v *viper.Viper, path string) {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return
	}
	if v == nil {
		return
	}

	subViper := v.Sub("default")
	if subViper == nil {
		subViper = viper.New()
	}
	subViper.SetConfigType("toml")

	fmt.Printf("Parsing saved config from working directory %s ", path)

	subViper.SetConfigFile(path)
	err := subViper.MergeInConfig()
	if err != nil {
		log.Error("Config error in " + path + ":" + err.Error())
	}

	subViper.Unmarshal(&conf)

}

func (conf *Config) IsEligibleForPrinting(module int, level string) bool {
	//Always print state
	if level == "STATE" {
		return true
	}
	var lvl int
	lvl = 0
	switch level {
	case "ERROR", "ALERT":
		lvl = NumLvlError
		break
	case "WARN", "START":
		lvl = NumLvlWarn
		break
	case "INFO", "TEST", "BENCH", "ALERTOK":
		lvl = NumLvlInfo
		break
	case "DEBUG":
		lvl = NumLvlDebug
		break
	}

	if lvl > 0 {
		switch {
		case module == ConstLogModGeneral:
			return conf.LogLevel >= lvl
		case module == ConstLogModWriterElection:
			if conf.LogWriterElection {
				return conf.LogWriterElectionLevel >= lvl
			}
		case module == ConstLogModSST:
			if conf.LogSST {
				return conf.LogSSTLevel >= lvl
			}
		case module == ConstLogModHeartBeat:
			if conf.LogHeartbeat {
				return conf.LogHeartbeatLevel >= lvl
			}
		case module == ConstLogModConfigLoad:
			if conf.LogConfigLoad {
				return conf.LogConfigLoadLevel >= lvl
			}
		case module == ConstLogModGit:
			if conf.LogGit {
				return conf.LogGitLevel >= lvl
			}
		case module == ConstLogModBackupStream:
			if conf.LogBackupStream {
				return conf.LogBackupStreamLevel >= lvl
			}
		case module == ConstLogModOrchestrator:
			if conf.LogOrchestrator {
				return conf.LogOrchestratorLevel >= lvl
			}
		case module == ConstLogModVault:
			if conf.LogVault {
				return conf.LogVaultLevel >= lvl
			}
		case module == ConstLogModTopology:
			if conf.LogTopology {
				return conf.LogTopologyLevel >= lvl
			}
		case module == ConstLogModProxy:
			if conf.LogProxy {
				return conf.LogProxyLevel >= lvl
			}
		case module == ConstLogModProxySQL:
			if conf.ProxysqlDebug {
				return conf.ProxysqlLogLevel >= lvl
			}
		case module == ConstLogModHAProxy:
			if conf.HaproxyDebug {
				return conf.HaproxyLogLevel >= lvl
			}
		case module == ConstLogModProxyJanitor:
			if conf.ProxyJanitorDebug {
				return conf.ProxyJanitorLogLevel >= lvl
			}
		case module == ConstLogModMaxscale:
			if conf.MxsDebug {
				return conf.MxsLogLevel >= lvl
			}
		case module == ConstLogModGraphite:
			if conf.LogGraphite {
				return conf.LogGraphiteLevel >= lvl
			}
		case module == ConstLogModPurge:
			if conf.LogBinlogPurge {
				return conf.LogBinlogPurgeLevel >= lvl
			}
		case module == ConstLogModTask:
			if conf.LogTask {
				return conf.LogTaskLevel >= lvl
			}
		case module == ConstLogModExternalScript:
			if conf.LogExternalScript {
				return conf.LogExternalScriptLevel >= lvl
			}
		case module == ConstLogModRestic:
			return conf.LogResticLevel >= lvl
		case module == ConstLogModMailer:
			return conf.LogMailerLevel >= lvl
		case module == ConstLogModSupport:
			return conf.LogSupportLevel >= lvl
		case module == ConstLogModStats:
			return conf.LogStatsLevel >= lvl
		case module == ConstLogModSQL:
			return conf.LogSQLLevel >= lvl
		case module == ConstLogModApp:
			return conf.LogAppLevel >= lvl
		case module == ConstLogModDbErrors:
			return conf.LogLevelDatabaseErrors >= lvl
		case module == ConstLogModDbSlowquery:
			return conf.LogLevelDatabaseSlowquery >= lvl
		case module == ConstLogModDbOptimize:
			return conf.LogLevelDatabaseOptimize >= lvl
		case module == ConstLogModDbAudit:
			return conf.LogLevelDatabaseAudit >= lvl
		case module == ConstLogModDbSqlErrors:
			return conf.LogLevelDatabaseSqlErrors >= lvl
		case module == ConstLogModPlugin:
			if conf.LogPlugin {
				return conf.LogPluginLevel >= lvl
			}
		case module == ConstLogModArbitration:
			if conf.LogArbitration {
				return conf.LogArbitrationLevel >= lvl
			}
		case module == ConstLogModMaintenance:
			return true // always eligible; routing is handled by MaintenanceLogrus
		}
	}

	return false
}

func (conf *Config) SetLogOutput(out io.Writer) {
	log.SetOutput(out)
}

func ToLogrusLevel(l int) log.Level {
	if l > 4 {
		l = 4
	}
	switch l {
	case 2:
		return log.WarnLevel
	case 3:
		return log.InfoLevel
	case 4:
		return log.DebugLevel
	}
	//Always return at least error level to make sure Logger not exit
	return log.ErrorLevel
}

func (conf *Config) GetGraphiteTemplateList() map[string]bool {
	return map[string]bool{
		ConstGraphiteTemplateNone:    true,
		ConstGraphiteTemplateMinimal: true,
		ConstGraphiteTemplateGrafana: true,
		ConstGraphiteTemplateAll:     true,
	}
}

type JobResult struct {
	Xtrabackup            bool `json:"xtrabackup"`
	Mariabackup           bool `json:"mariabackup"`
	Zfssnapback           bool `json:"zfssnapback"`
	Optimize              bool `json:"optimize"`
	Reseedxtrabackup      bool `json:"reseedxtrabackup"`
	Reseedmariabackup     bool `json:"reseedmariabackup"`
	Flashbackxtrabackup   bool `json:"flashbackxtrabackup"`
	Flashbackmariadbackup bool `json:"flashbackmariadbackup"`
	Stop                  bool `json:"stop"`
	Start                 bool `json:"start"`
	Restart               bool `json:"restart"`
}

type Task struct {
	Id      int64  `json:"id" db:"id"`
	Task    string `json:"task" db:"task"`
	Port    int    `json:"port" db:"port"`
	Server  string `json:"server" db:"server"`
	Done    int    `json:"done" db:"done"`
	State   int    `json:"state" db:"state"`
	Result  string `json:"result,omitempty" db:"result"`
	Payload string `json:"payload,omitempty" db:"payload"`
	Start   int64  `json:"start" db:"utc_start"`
	End     int64  `json:"end,omitempty" db:"utc_end"`
}

func (t *Task) Set(nt Task) {
	t.Id = nt.Id
	t.Task = nt.Task
	t.Port = nt.Port
	t.Server = nt.Server
	t.Done = nt.Done
	t.State = nt.State
	t.Result = nt.Result
	t.Payload = nt.Payload
	t.Start = nt.Start
	t.End = nt.End
}

// settingJSONKeys maps each setting (its TOML key) to the key of its value in the configuration's
// JSON (the field's json tag), built once from the Config struct's tags.
var settingJSONKeys = sync.OnceValue(func() map[string]string {
	m := map[string]string{}
	t := reflect.TypeOf(Config{})
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		key, _, _ := strings.Cut(f.Tag.Get("mapstructure"), ",")
		js, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if key == "" || key == "-" || js == "" || js == "-" {
			continue
		}
		if _, dup := m[key]; !dup {
			m[key] = js
		}
	}
	return m
})

// SettingJSONKey is the key of a setting's value in the configuration's JSON (the API's), false
// for a setting unknown or not in the JSON (a secret the JSON never carries).
func SettingJSONKey(key string) (string, bool) {
	js, ok := settingJSONKeys()[key]
	return js, ok
}

func GetLabels(v any) []string {
	t := reflect.TypeOf(v)
	labels := make([]string, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		jsonTag := field.Tag.Get("json")
		if jsonTag != "" {
			labels[i] = jsonTag
		} else {
			labels[i] = field.Name
		}
	}
	return labels
}

func GetLabelsAsMap(v any) map[string]bool {
	t := reflect.TypeOf(v)
	labels := make(map[string]bool, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		jsonTag := field.Tag.Get("json")
		if jsonTag != "" {
			parts := strings.Split(jsonTag, ",")
			if len(parts) > 1 {
				jsonTag = parts[0]
			}
			labels[jsonTag] = true
		} else {
			labels[field.Name] = true
		}
	}
	return labels
}

type ServerTaskList struct {
	ServerURL string `json:"serverUrl"`
	Tasks     []Task `json:"tasks"`
}

type JobEntries struct {
	Header  map[string]bool           `json:"header"`
	Servers map[string]ServerTaskList `json:"servers"`
}

// logModuleTagEntry is one row of the canonical module<->tag table:
// logModuleTagTable. GetTagsForLog, ModuleFromTag, and IsTaskLogModule are
// all derived from it (via the lookup maps built in init() below) instead of
// each being its own independently hand-maintained switch — that used to
// mean four places (this pair, cluster.LogModuleWithFieldsPrintf's
// task/general routing switch, and this same pair's test cases) had to be
// kept in sync by comment alone, and did in fact drift (a module added here
// without a matching case in GetTagsForLog/ModuleFromTag/IsTaskLogModule —
// see config/log_tags_test.go's completeness test, which exists specifically
// to catch that class of gap next time).
type logModuleTagEntry struct {
	module int
	tag    string
	// isTask: true routes to a cluster's "task" HttpLog buffer rather than
	// "general" — see IsTaskLogModule and cluster.LogModuleWithFieldsPrintf
	// (cluster/cluster_log.go), which now calls IsTaskLogModule directly
	// instead of duplicating this list as its own switch.
	isTask bool
}

var logModuleTagTable = []logModuleTagEntry{
	{ConstLogModGeneral, "general", false},
	{ConstLogModWriterElection, "election", false},
	{ConstLogModSST, "sst", true},
	{ConstLogModHeartBeat, "heartbeat", false},
	{ConstLogModConfigLoad, "conf", false},
	{ConstLogModGit, "git", false},
	{ConstLogModSupport, "support", false},
	{ConstLogModBackupStream, "backup", true},
	{ConstLogModOrchestrator, "orchestrator", false},
	{ConstLogModVault, "vault", false},
	{ConstLogModTopology, "topology", false},
	{ConstLogModProxy, "proxy", false},
	{ConstLogModProxySQL, "proxysql", false},
	{ConstLogModHAProxy, "haproxy", false},
	{ConstLogModProxyJanitor, "prxjanitor", false},
	{ConstLogModMaxscale, "maxscale", false},
	{ConstLogModGraphite, "graphite", false},
	{ConstLogModPurge, "purge", false},
	{ConstLogModTask, "job", true},
	{ConstLogModExternalScript, "externalscript", false},
	{ConstLogModStats, "stats", false},
	{ConstLogModSQL, "sql", false},
	{ConstLogModApp, "app", false},
	{ConstLogModRestic, "restic", true},
	{ConstLogModMailer, "mailer", false},
	{ConstLogModDbErrors, "errorlog", true},
	{ConstLogModDbSlowquery, "slowquery", true},
	{ConstLogModDbOptimize, "optimize", true},
	{ConstLogModDbAudit, "auditlog", true},
	{ConstLogModDbSqlErrors, "sqlerrorlog", true},
	{ConstLogModPlugin, "plugin", false},
	{ConstLogModMaintenance, "maintenance", false},
	{ConstLogModArbitration, "arbitration", false},
	{ConstLogModUncategorized, "uncategorized", false},
}

var (
	logModuleToTag  = make(map[int]string, len(logModuleTagTable))
	logTagToModule  = make(map[string]int, len(logModuleTagTable))
	logModuleIsTask = make(map[int]bool, len(logModuleTagTable))
)

func init() {
	for _, e := range logModuleTagTable {
		logModuleToTag[e.module] = e.tag
		logTagToModule[e.tag] = e.module
		logModuleIsTask[e.module] = e.isTask
	}
}

// GetTagsForLog returns the short tag written to a log line's `module=`
// field for module, or "" if module has no entry in logModuleTagTable.
func GetTagsForLog(module int) string {
	return logModuleToTag[module]
}

// ModuleFromTag is the mechanical inverse of GetTagsForLog: it recovers the
// module id from the tag string written to a log line's `module=` field (used
// when reconstructing HttpMessage entries read back from on-disk log history,
// where only the tag survives, not the original int). An unrecognized or
// empty tag returns ConstLogModUncategorized rather than ConstLogModGeneral,
// matching GetTagsForLog's own "no real module info" sentinel.
func ModuleFromTag(tag string) int {
	if m, ok := logTagToModule[tag]; ok {
		return m
	}
	return ConstLogModUncategorized
}

// IsTaskLogModule reports whether module lands in a cluster's "task" HttpLog
// buffer rather than its "general" one — used both by
// cluster.LogModuleWithFieldsPrintf (cluster/cluster_log.go) directly, and by
// the on-disk log-history API to reconstruct the same general/task split for
// a module id read back from a log line.
func IsTaskLogModule(module int) bool {
	return logModuleIsTask[module]
}

// If task is about backup and reseed, it will use log backup stream else will use log task
func GetModuleNameForTask(task string) string {
	// check if input compatible with TaskName type

	switch TaskName(task) {
	case ConstTaskDump, ConstTaskMydumper, ConstTaskXB, ConstTaskMB, ConstTaskReseedXB, ConstTaskReseedMB, ConstTaskReseedDump, ConstTaskFlashXB, ConstTaskFlashMB, ConstTaskFlashDump:
		return ConstLogNameBackupStream
	case ConstTaskError:
		return ConstLogNameDbErrors
	case ConstTaskSlowQuery:
		return ConstLogNameDbSlowquery
	default:
		return ConstLogNameTask
	}
}

func GetIndexFromModuleName(module string) int {
	switch module {
	case ConstLogNameGeneral:
		return ConstLogModGeneral
	case ConstLogNameWriterelection:
		return ConstLogModWriterElection
	case ConstLogNameSST:
		return ConstLogModSST
	case ConstLogNameHeartBeat:
		return ConstLogModHeartBeat
	case ConstLogNameConfigLoad:
		return ConstLogModConfigLoad
	case ConstLogNameGit:
		return ConstLogModGit
	case ConstLogNameBackupStream:
		return ConstLogModBackupStream
	case ConstLogNameOrchestrator:
		return ConstLogModOrchestrator
	case ConstLogNameVault:
		return ConstLogModVault
	case ConstLogNameTopology:
		return ConstLogModTopology
	case ConstLogNameProxy:
		return ConstLogModProxy
	case ConstLogNameProxySQL:
		return ConstLogModProxySQL
	case ConstLogNameHAProxy:
		return ConstLogModHAProxy
	case ConstLogNameProxyJanitor:
		return ConstLogModProxyJanitor
	case ConstLogNameMaxscale:
		return ConstLogModMaxscale
	case ConstLogNameGraphite:
		return ConstLogModGraphite
	case ConstLogNamePurge:
		return ConstLogModPurge
	case ConstLogNameTask:
		return ConstLogModTask
	case ConstLogNameExternalScript:
		return ConstLogModExternalScript
	case ConstLogNameStats:
		return ConstLogModStats
	case ConstLogNameLogSQL:
		return ConstLogModSQL
	case ConstLogNameApp:
		return ConstLogModApp
	case ConstLogNameSupport:
		return ConstLogModSupport
	case ConstLogNameRestic:
		return ConstLogModRestic
	case ConstLogNameMailer:
		return ConstLogModMailer
	case ConstLogNameDbErrors:
		return ConstLogModDbErrors
	case ConstLogNameDbSlowquery:
		return ConstLogModDbSlowquery
	case ConstLogNameDbOptimize:
		return ConstLogModDbOptimize
	case ConstLogNameDbAuditlog:
		return ConstLogModDbAudit
	case ConstLogNameDbSqlError:
		return ConstLogModDbSqlErrors
	case ConstLogNamePlugin:
		return ConstLogModPlugin
	case ConstLogNameArbitration:
		return ConstLogModArbitration
	}
	return -1
}

func IsValidLogLevel(lvl string) bool {
	switch lvl {
	case LvlErr, LvlWarn, LvlInfo, LvlDbg:
		return true
	}
	return false
}

type LogEntry struct {
	Server string `json:"server"`
	Log    string `json:"log"`
	Level  string `json:"level"`
}

func (conf *Config) IsVariableImmutable(v string) bool {
	_, ok := conf.GetImmuableFlag(v)
	return ok
}

func (conf *Config) IsVariableServerLevel(v string) bool {
	_, ok := conf.GetImmuableFlag(v)
	return ok
}

func (conf *Config) SetApiTokenTimeout(value int) {
	conf.TokenTimeout = value
}

// SwitchCloud18MarketplaceBAUClientStorage declares the cluster's remote backup repository as
// the client's own storage: the remote archive is still measured in BAU but never priced.
func (conf *Config) SwitchCloud18MarketplaceBAUClientStorage() {
	conf.Cloud18MarketplaceBAUClientStorage = !conf.Cloud18MarketplaceBAUClientStorage
}

func (conf *Config) SwitchCloud18Shared() {
	if conf.Cloud18 {
		conf.Cloud18Shared = !conf.Cloud18Shared
	}
}

func (conf *Config) SwitchCloud18Alert() {
	conf.Cloud18Alert = !conf.Cloud18Alert
}

func (conf *Config) SwitchCloud18() {
	conf.Cloud18 = !conf.Cloud18
}

// MonitorAPIURL is the URL bootstraps reach this replication-manager at: the
// REPLICATION_MANAGER_URL written into namespaces and SSH environments, and the
// apiUrl its heartbeat advertises to its active/standby peer (#1942).
func (conf *Config) MonitorAPIURL() string {
	return "https://" + conf.MonitorAddress + ":" + conf.APIPort
}

// IsEnterprisePlan: registered to Cloud18 on a partner or support plan, which grants the
// enterprise features (arbitration, the enterprise plugins). The plan is self-declared; the
// CRM checks it afterwards.
func (conf *Config) IsEnterprisePlan() bool {
	if conf.Cloud18GitUser == "" {
		return false
	}
	plan := strings.ToLower(strings.TrimSpace(conf.Cloud18SubscriptionPlan))
	return plan == "support" || plan == "partner" || plan == "support-services"
}

// IsEligibleForArbitration: arbitration may run on this instance. A support or partner plan
// unlocks it; once unlocked on the instance's release line it stays unlocked, whatever the plan,
// the licence or the registration says afterwards (ArbitrationUnlocked, T34, #2529).
func (conf *Config) IsEligibleForArbitration() bool {
	return ArbitrationUnlocked() || conf.IsEnterprisePlan()
}

func (conf *Config) SetRestoreConfigOnStart(val bool) {
	conf.ConfRestoreOnStart = val
}

func (conf *Config) SetLogGitLevel(value int) {
	conf.LogGitLevel = value
	if value > 0 {
		conf.LogGit = true
	} else {
		conf.LogGit = false
	}
	// Git push cadence lives in git-monitoring-ticker, INDEPENDENT of log
	// verbosity. Previously value==4 secretly dropped the ticker to 30s (and any
	// other value clobbered it to 300s), so enabling git debug logging silently
	// 10x'd the push cadence against every client — invisible to operators.
	// Real config changes push on-change via the ConfigManager queue, so the
	// timer is only a safety net; leave its cadence to git-monitoring-ticker.
	// A deliberate fast-git debug mode must be an explicit admin toggle that
	// raises a standing state-machine warning (cf. WARN0181 split-brain sim),
	// never a side effect of the log level.
}

func (conf *Config) SetLogSupportLevel(value int) {
	conf.LogSupportLevel = value
	if value > 0 {
		conf.LogSupport = true
	} else {
		conf.LogSupport = false
	}
}

func (conf *Config) GetImmutableChecksum() (hash.Hash, error) {
	new_h := md5.New()

	Container := make([]string, 0)

	for k, v := range CopyImmuableFlags(conf.ImmuableFlagMap) {
		if IsAliasKey(k) {
			// never saved: its current name carries the value (a legacy name of a secret is not
			// a secret to the registry, its value would be summed in clear)
			continue
		}
		if _, ok := conf.Secrets.Lookup(k); !ok {
			Container = append(Container, fmt.Sprintf("%s=%v", k, v))
		}
	}

	misc.SortKeysAsc(Container)

	js, err := json.Marshal(Container)
	if err != nil {
		return new_h, err
	}

	_, err = io.Copy(new_h, bytes.NewBuffer(js))
	return new_h, err
}

func (conf *Config) GetSecretChecksum() (hash.Hash, error) {
	new_h := md5.New()

	Container := make([]string, 0)

	for k, v := range conf.Secrets.Snapshot() {
		Container = append(Container, fmt.Sprintf("%s=%v", k, v))
	}

	misc.SortKeysAsc(Container)

	js, err := json.Marshal(Container)
	if err != nil {
		return new_h, err
	}

	_, err = io.Copy(new_h, bytes.NewBuffer(js))
	return new_h, err
}

func (conf *Config) CreateGitlabProjects() {
	if conf.Cloud18PasswordRealmOnly() {
		// registered with project tokens: the kept password never goes to GitLab's password grant
		// (the reconnect declares the projects)
		return
	}
	acces_tok, err := githelper.GetGitLabTokenBasicAuth(conf.Cloud18GitUser, conf.GetDecryptedValue("cloud18-gitlab-password"), conf.IsEligibleForPrinting(ConstLogModGit, LvlDbg))
	if err != nil {
		if conf.Verbose || conf.IsEligibleForPrinting(ConstLogModGit, LvlErr) {
			// the user, never the password
			log.Errorf("GitLab login of %s failed: %s", conf.Cloud18GitUser, err)
		}
		return
	}

	uid, err := githelper.GetGitLabUserId(acces_tok, conf.IsEligibleForPrinting(ConstLogModGit, LvlDbg))
	if err != nil {
		if conf.Verbose || conf.IsEligibleForPrinting(ConstLogModGit, LvlDbg) {
			log.Error(err.Error() + "\n")
		}
		return
	} else if uid == 0 {
		if conf.Verbose || conf.IsEligibleForPrinting(ConstLogModGit, LvlDbg) {
			log.Error("Invalid user Id \n")
		}
		return
	}

	repopath := conf.Cloud18Domain + "/" + conf.Cloud18SubDomain + "-" + conf.Cloud18SubDomainZone
	name := conf.Cloud18SubDomain + "-" + conf.Cloud18SubDomainZone

	githelper.GitLabCreateProject(conf.Secrets.Get("git-acces-token").Value, name, repopath, conf.Cloud18Domain, uid, conf.IsEligibleForPrinting(ConstLogModGit, LvlDbg))
	githelper.GitLabCreatePullProject(conf.Secrets.Get("git-acces-token").Value, name, repopath, conf.Cloud18Domain, uid, conf.IsEligibleForPrinting(ConstLogModGit, LvlDbg))
}

func (conf *Config) SetMailSmtpAddr(value string) {
	conf.MailSMTPAddr = value
}

func (conf *Config) SetMailSmtpPassword(value string) {
	conf.MailSMTPPassword = value
}

func (conf *Config) SetMailSmtpUser(value string) {
	conf.MailSMTPUser = value
}

func (conf *Config) SetMailFrom(value string) {
	conf.MailFrom = value
}

func (conf *Config) SetMailTo(value string) {
	conf.MailTo = value
}

func (conf *Config) SwitchMailSmtpTlsSkipVerify() {
	conf.MailSMTPTLSSkipVerify = !conf.MailSMTPTLSSkipVerify
}

// ResticDurationChecker checks if the duration string is valid for restic retention
// The duration string should be in the format of "1y2m3d4h"
func ResticDurationChecker(keep string) bool {
	keep = strings.ToLower(keep)
	r := regexp.MustCompile(`^(\d+y)?(\d+m)?(\d+d)?(\d+h)?$`)

	return r.MatchString(keep)
}

// ResticDurationChecker checks if the duration string is valid for restic retention
// The duration string should be in the format of "1y2m3d4h"
func (conf *Config) CheckKeepWithin() error {
	if !ResticDurationChecker(conf.BackupKeepWithin) {
		return fmt.Errorf("Invalid duration format 'backup-keep-within': %s", conf.BackupKeepWithin)
	}

	if !ResticDurationChecker(conf.BackupKeepWithinHourly) {
		return fmt.Errorf("Invalid duration format 'backup-keep-within-hourly': %s", conf.BackupKeepWithinHourly)
	}

	if !ResticDurationChecker(conf.BackupKeepWithinDaily) {
		return fmt.Errorf("Invalid duration format 'backup-keep-within-daily': %s", conf.BackupKeepWithinDaily)
	}

	if !ResticDurationChecker(conf.BackupKeepWithinWeekly) {
		return fmt.Errorf("Invalid duration format 'backup-keep-within-weekly': %s", conf.BackupKeepWithinWeekly)
	}

	if !ResticDurationChecker(conf.BackupKeepWithinMonthly) {
		return fmt.Errorf("Invalid duration format 'backup-keep-within-monthly': %s", conf.BackupKeepWithinMonthly)
	}

	if !ResticDurationChecker(conf.BackupKeepWithinYearly) {
		return fmt.Errorf("Invalid duration format 'backup-keep-within-yearly': %s", conf.BackupKeepWithinYearly)
	}

	return nil
}

func isValidResticMode(value int) bool {
	if value == 0 {
		return true
	}
	if value < 600 || value > 777 {
		return false
	}
	_, err := strconv.ParseUint(strconv.Itoa(value), 8, 32)
	return err == nil
}

func parseResticMode(value int, defaultMode os.FileMode) os.FileMode {
	if value <= 0 {
		return defaultMode
	}
	if !isValidResticMode(value) {
		return defaultMode
	}

	parsed, err := strconv.ParseUint(strconv.Itoa(value), 8, 32)
	if err != nil {
		return defaultMode
	}

	return os.FileMode(parsed)
}

// ValidateBackupArchiveMode checks that mode is one of the supported
// backup-archive-mode values: none, restic-local, restic-aws, restic-sftp.
func (conf *Config) ValidateBackupArchiveMode(mode string) error {
	switch mode {
	case ConstBackupArchiveModeNone, ConstBackupArchiveModeResticLocal, ConstBackupArchiveModeResticAws, ConstBackupArchiveModeResticSftp:
		return nil
	default:
		return NewValidationError("backup-archive-mode", mode, "expected one of: none, restic-local, restic-aws, restic-sftp")
	}
}

// applyBackupArchiveModeFlags derives the legacy backup-restic / backup-restic-aws
// flags from the canonical backup-archive-mode so existing Restic code paths
// keep working unchanged.
func (conf *Config) applyBackupArchiveModeFlags() {
	switch conf.BackupArchiveMode {
	case ConstBackupArchiveModeNone:
		conf.BackupRestic = false
		conf.BackupResticAws = false
	case ConstBackupArchiveModeResticAws:
		conf.BackupRestic = true
		conf.BackupResticAws = true
	case ConstBackupArchiveModeResticLocal, ConstBackupArchiveModeResticSftp:
		conf.BackupRestic = true
		conf.BackupResticAws = false
	}
}

// ApplyBackupArchiveMode validates and sets backup-archive-mode, deriving the
// underlying backup-restic / backup-restic-aws flags used by the Restic integration.
func (conf *Config) ApplyBackupArchiveMode(mode string) error {
	if err := conf.ValidateBackupArchiveMode(mode); err != nil {
		return err
	}
	conf.BackupArchiveMode = mode
	conf.applyBackupArchiveModeFlags()
	return nil
}

// IsS3ResticRepository reports whether repoPath uses restic's S3 backend
// ("s3:" prefix). repoPath is expected to already be trimmed of surrounding
// whitespace, as is the case for BackupResticLocalRepository after
// NormalizeBackupArchiveMode has run. Restic treats the scheme prefix as
// case-sensitive, so this match is exact-case to match restic's own behavior.
func IsS3ResticRepository(repoPath string) bool {
	return strings.HasPrefix(repoPath, "s3:")
}

// IsSftpResticRepository reports whether repoPath uses restic's sftp backend
// ("sftp:" prefix). repoPath is expected to already be trimmed of surrounding
// whitespace, as is the case for BackupResticLocalRepository after
// NormalizeBackupArchiveMode has run. Restic treats the scheme prefix as
// case-sensitive, so this match is exact-case to match restic's own behavior.
func IsSftpResticRepository(repoPath string) bool {
	return strings.HasPrefix(repoPath, "sftp:")
}

// DeriveBackupArchiveModeFromFlags computes the canonical backup-archive-mode
// for the given backup-restic / backup-restic-aws flag values. For the
// restic-local vs restic-sftp ambiguity (both map to backup-restic=true,
// backup-restic-aws=false), the configured repository path is inspected for
// an "sftp:" prefix. Callers that mutate the legacy flags should compute the
// resulting mode with this helper and apply it via ApplyBackupArchiveMode (or
// Cluster.SetBackupArchiveMode) so backup-restic / backup-restic-aws stay in
// a combination the canonical mode can represent.
func (conf *Config) DeriveBackupArchiveModeFromFlags(backupRestic, backupResticAws bool) string {
	switch {
	case !backupRestic:
		return ConstBackupArchiveModeNone
	case backupResticAws:
		return ConstBackupArchiveModeResticAws
	case IsSftpResticRepository(conf.BackupResticLocalRepository):
		return ConstBackupArchiveModeResticSftp
	default:
		return ConstBackupArchiveModeResticLocal
	}
}

// NormalizeBackupArchiveMode resolves backup-archive-mode at startup. Configs
// predating this setting only have backup-restic / backup-restic-aws /
// backup-restic-local-repository (sftp: prefix), so an empty or "none" value
// contradicted by a legacy backup-restic=true is re-derived from those flags.
// Once resolved, backup-restic / backup-restic-aws are kept in sync with it.
// It also trims BackupResticLocalRepository so IsS3ResticRepository /
// IsSftpResticRepository can match prefixes without re-trimming.
//
// This is only called from Cluster.Init() at startup. If the server gains
// support for hot-reloading TOML configuration, a backup-archive-mode (or
// backup-restic-local-repository) value added or changed while the server is
// running would be loaded by Viper but never normalized/trimmed here, and
// callers reading these fields directly may see stale or inconsistent state
// until the cluster is reinitialized.
func (conf *Config) NormalizeBackupArchiveMode() {
	conf.BackupResticLocalRepository = strings.TrimSpace(conf.BackupResticLocalRepository)

	invalidValue := conf.ValidateBackupArchiveMode(conf.BackupArchiveMode) != nil
	needsMigration := invalidValue ||
		(conf.BackupArchiveMode == ConstBackupArchiveModeNone && conf.BackupRestic)

	if needsMigration {
		if invalidValue {
			log.WithFields(log.Fields{"cluster": "none", "type": "log", "module": "config"}).
				Warnf("Invalid backup-archive-mode value %q, migrating from legacy backup-restic/backup-restic-aws settings", conf.BackupArchiveMode)
		}
		conf.BackupArchiveMode = conf.DeriveBackupArchiveModeFromFlags(conf.BackupRestic, conf.BackupResticAws)
	}

	conf.applyBackupArchiveModeFlags()
	conf.NormalizeResticS3Mode()
}

// ValidateResticS3Mode reports an error when mode is not one of the allowed
// backup-restic-s3-mode values: auto, new, legacy.
func (conf *Config) ValidateResticS3Mode(mode string) error {
	switch mode {
	case ConstResticS3ModeAuto, ConstResticS3ModeNew, ConstResticS3ModeLegacy:
		return nil
	default:
		return NewValidationError("backup-restic-s3-mode", mode, "expected one of: auto, new, legacy")
	}
}

// NormalizeResticS3Mode maps an empty or invalid BackupResticS3Mode to "auto".
// Called from NormalizeBackupArchiveMode so it runs once at cluster init time.
func (conf *Config) NormalizeResticS3Mode() {
	if conf.ValidateResticS3Mode(conf.BackupResticS3Mode) != nil {
		conf.BackupResticS3Mode = ConstResticS3ModeAuto
	}
}

func (conf *Config) ValidateResticPermissions() error {
	if !isValidResticMode(conf.BackupResticDirMode) {
		return NewValidationError("backup-restic-dir-mode", conf.BackupResticDirMode, "expected octal value in 6xx/7xx range, like 700")
	}
	if !isValidResticMode(conf.BackupResticFileMode) {
		return NewValidationError("backup-restic-file-mode", conf.BackupResticFileMode, "expected octal value in 6xx/7xx range, like 600")
	}
	return nil
}

func (conf *Config) GetResticDirMode() os.FileMode {
	return parseResticMode(conf.BackupResticDirMode, 0700)
}

func (conf *Config) GetResticFileMode() os.FileMode {
	return parseResticMode(conf.BackupResticFileMode, 0600)
}

func (conf *Config) GetResticTimeout() time.Duration {
	if conf.BackupResticTimeout <= 0 {
		return 2 * time.Hour
	}
	return time.Duration(conf.BackupResticTimeout) * time.Second
}

func (conf *Config) GetResticDumpTimeout() time.Duration {
	if conf.BackupResticDumpTimeout <= 0 {
		return conf.GetResticTimeout()
	}
	return time.Duration(conf.BackupResticDumpTimeout) * time.Second
}

type MeasurementConfig struct {
	Min      int
	Max      int
	Required bool
	Bytes    bool
}

func (m MeasurementConfig) String() string {
	var parts []string
	if m.Min > 0 {
		parts = append(parts, fmt.Sprintf("min:%d", m.Min))
	}
	if m.Max > 0 {
		parts = append(parts, fmt.Sprintf("max:%d", m.Max))
	}
	if m.Required {
		parts = append(parts, "required")
	}
	if m.Bytes {
		parts = append(parts, "bytes")
	}
	return strings.Join(parts, ", ")
}

var mUnits []string = []string{"0", "K", "M", "G", "T", "P", "E", "Z", "Y"}

type ErrorMeasurement struct {
	Field   string
	Old     string
	New     string
	Message string
}

func (e ErrorMeasurement) Error() string {
	return fmt.Sprintf("Old: %s, New: %s, Message: %s", e.Old, e.New, e.Message)
}

type ErrorConfigs []ErrorMeasurement

func (e ErrorConfigs) Error() string {
	var sb strings.Builder
	for _, v := range e {
		sb.WriteString(fmt.Sprintf("Field: %s, Error: %s\n", v.Field, v.Error()))
	}
	return sb.String()
}

func ParseConfigMeasurement(conf interface{}, defaultmap map[string]interface{}, clampToLimit bool) ErrorConfigs {
	errormap := make(ErrorConfigs, 0)
	if conf == nil {
		return errormap
	}

	to := reflect.TypeOf(conf).Elem()
	vo := reflect.ValueOf(conf).Elem()

	for i := 0; i < to.NumField(); i++ {
		f := to.Field(i)
		// Not measured field
		tag, ok := f.Tag.Lookup("measurement")
		if !ok {
			continue
		}

		// Not string field, no need to parse
		v, ok := vo.Field(i).Interface().(string)
		if !ok {
			continue
		}

		mtag, err := GetTagDetails(tag)
		if err != nil {
			errormap = append(errormap, ErrorMeasurement{Field: f.Name, Old: v, New: v, Message: fmt.Sprintf("error parsing tag for %s: %s", f.Name, err)})
			continue
		}

		if mtag.Parent != "" {
			// Check if parent is bool with true value
			pvb, ok := vo.FieldByName(mtag.Parent).Interface().(bool)
			if !ok || !pvb {
				// Parent is not bool or false, skip parsing
				continue
			}
		}

		// Parse unit measurement
		val, err := ParseUnitMeasurement(mtag, v, clampToLimit)
		if err != nil {
			dvalue, ok := defaultmap[f.Tag.Get("mapstructure")]
			if !ok {
				errormap = append(errormap, ErrorMeasurement{Field: f.Name, Old: v, New: v, Message: fmt.Sprintf("error parsing %s with no default: %s", f.Name, err)})
				continue
			}

			// fallback to default value
			val = dvalue.(string)
			errormap = append(errormap, ErrorMeasurement{Field: f.Name, Old: v, New: val, Message: fmt.Sprintf("error parsing %s: %s", f.Name, err)})
		}

		if !vo.Field(i).CanSet() {
			errormap = append(errormap, ErrorMeasurement{Field: f.Name, Old: v, New: v, Message: fmt.Sprintf("field %s is not settable", f.Name)})
			continue
		}

		vo.Field(i).SetString(val)
	}

	return errormap
}

// GetMeasurementTag returns the measurement tag of the field by the toml key
// The measurement tag is defined in the struct tag with the key "measurement"
// The measurement tag is used to convert the value to the base unit
// The format of the measurement tag is "base, [required, bytes]"
func GetMeasurementTag(s interface{}, tag string, list ...string) (map[string]string, error) {
	m := make(map[string]string)

	to := reflect.TypeOf(s)
	if to.Kind() == reflect.Ptr {
		to = to.Elem()
	}

	if tag == "name" {
		for _, fname := range list {
			f, ok := to.FieldByName(fname)
			if ok {
				m[fname] = f.Tag.Get("measurement")
			} else {
				return m, fmt.Errorf("field %s not found", fname)
			}
		}
	} else {
		for i := 0; i < to.NumField(); i++ {
			f := to.Field(i)
			ftag := strings.Split(f.Tag.Get(tag), ",")[0]
			if slices.Contains(list, ftag) {
				m[ftag] = f.Tag.Get("measurement")
			}
		}

		for _, fname := range list {
			if _, ok := m[fname]; !ok {
				return m, fmt.Errorf("field %s not found", fname)
			}
		}
	}

	return m, nil
}

type MeasurementTag struct {
	Parent   string
	Base     string
	IsBytes  bool
	Required bool
	Idx      int
	Min      int
	Max      int
}

func GetTagDetails(tag string) (*MeasurementTag, error) {
	result := &MeasurementTag{}
	/* Tag format: base, [required, bytes, min:, max:] */
	// measurement tag should have value
	if tag == "" {
		return nil, fmt.Errorf("tag cannot be empty, allowed values : %v", mUnits)
	}

	// split tag into base and optional parts
	parts := strings.Split(tag, ",")
	if parts[0] == "" {
		return nil, fmt.Errorf("base cannot be empty, use 0 for default")
	}

	// get base unit
	base := strings.ToUpper(strings.TrimSpace(parts[0]))
	if slices.Contains(mUnits, base) {
		result.Idx = slices.Index(mUnits, base)
	} else {
		return nil, fmt.Errorf("invalid unit: %s", base)
	}

	if len(parts) > 1 {
		for _, p := range parts[1:] {
			trimmed := strings.TrimSpace(p)
			if trimmed == "bytes" {
				result.IsBytes = true
			}
			if trimmed == "required" {
				result.Required = true
			}
			if strings.HasPrefix(trimmed, "min:") {
				min, _ := strconv.Atoi(strings.Split(trimmed, ":")[1])
				if min < 0 {
					return nil, fmt.Errorf("min value should be bigger than 0")
				}

				result.Min = min
			}
			if strings.HasPrefix(trimmed, "max:") {
				max, _ := strconv.Atoi(strings.Split(trimmed, ":")[1])
				if max < 0 {
					return nil, fmt.Errorf("max value should be bigger than 0")
				}

				result.Max = max
			}
			if strings.HasPrefix(trimmed, "parent:") {
				parent := strings.Split(trimmed, ":")[1]
				result.Parent = strings.TrimSpace(parent)
			}
		}
	}

	return result, nil
}

func ParseUnitMeasurement(mtag *MeasurementTag, vstr string, clampToLimit bool) (string, error) {
	var unit string
	var vidx int
	var step int = 1000
	var result string = vstr

	// check if value is empty
	if vstr == "" {
		if mtag.Required {
			return result, fmt.Errorf("value is required")
		} else {
			return result, nil
		}
	}

	// convert value to upper case
	vstr = strings.ToUpper(strings.TrimSpace(vstr))

	/* Value format: <number>[<unit>] */
	// split value into number and unit
	// 1. (\d+) : number (required)
	// 2. ([K|M|G|T|P|E|Z|Y])? : unit (optional)
	// 3. (B)? : bytes (optional)
	r := regexp.MustCompile(`(?i)^(\d+(?:\.\d+)?)\s*([KMGTPEZY])?(B)?$`)
	matches := r.FindStringSubmatch(vstr)
	if len(matches) < 2 {
		return result, fmt.Errorf("invalid value: %s", vstr)
	}

	// get value
	vstr = matches[1]
	// convert value to integer
	val, err := strconv.Atoi(vstr)
	if err != nil {
		return result, fmt.Errorf("invalid value: %s", vstr)
	}

	// get unit
	unit = matches[2]

	// check if unit is empty
	if unit == "" {
		return vstr, nil
	}

	// check if unit is valid
	if !slices.Contains(mUnits, unit) {
		return result, fmt.Errorf("invalid unit: %s", unit)
	}

	// get unit index
	vidx = slices.Index(mUnits, unit)

	// unit should bigger than base
	if vidx < mtag.Idx {
		return result, fmt.Errorf("invalid minimum unit '%s': %s", mtag.Base, unit)
	}

	// convert step to 1024 if bytes
	if mtag.IsBytes {
		step = 1024
	}

	// convert value to base unit
	if vidx > mtag.Idx {
		for i := 0; i < vidx-mtag.Idx; i++ {
			val *= step
		}
	}

	if val < mtag.Min {
		if !clampToLimit {
			return result, fmt.Errorf("value should be bigger than %d", mtag.Min)
		}

		val = mtag.Min
	}

	if mtag.Max > 0 && val > mtag.Max {
		if !clampToLimit {
			return result, fmt.Errorf("value should be smaller than %d", mtag.Max)
		}

		val = mtag.Max
	}

	result = strconv.Itoa(val)

	return result, nil
}

func ParseUnitMeasurementToInt(tag, vstr string, clampToLimit bool) (int, error) {
	mtag, err := GetTagDetails(tag)
	if err != nil {
		return 0, err
	}

	valstr, err := ParseUnitMeasurement(mtag, vstr, clampToLimit)
	if err != nil {
		return 0, err
	}

	val, err := strconv.Atoi(valstr)
	if err != nil {
		return 0, fmt.Errorf("invalid value: %s", valstr)
	}

	return val, nil
}

func (conf *Config) LoadAppTemplateList() ([]string, error) {
	return conf.LoadAppTemplateListWithRefresh(false)
}

func (conf *Config) LoadAppTemplateListWithRefresh(forceRefresh bool) ([]string, error) {
	result := make([]string, 0)
	repoDir, syncErr := conf.SyncAppTemplateRepoCache(forceRefresh)
	if repoDir == "" {
		if errors.Is(syncErr, ErrAppTemplateRepoNotConfigured) {
			return result, nil
		}
		return result, syncErr
	}

	// Hold the read lock for the whole walk so a concurrent forced refresh
	// can't rename/delete repoDir mid-walk.
	unlock := LockAppTemplateRepoRead(repoDir)
	defer unlock()

	if _, statErr := os.Stat(repoDir); statErr != nil {
		// Nothing to fall back on (e.g. the first-ever sync failed and cleaned
		// up after itself).
		return result, syncErr
	}

	walkErr := filepath.WalkDir(repoDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Ext(d.Name()) != ".toml" {
			return nil
		}
		rel, err := filepath.Rel(repoDir, path)
		if err != nil {
			return nil
		}
		rel = strings.TrimSuffix(filepath.ToSlash(rel), ".toml")
		rel = strings.TrimSpace(rel)
		if rel != "" {
			result = append(result, rel)
		}
		return nil
	})
	if walkErr != nil {
		return result, walkErr
	}

	// syncErr may be non-nil here (e.g. a transient forced-refresh failure)
	// while result still holds the last-known-good list; return both instead
	// of discarding a still-usable list.
	return result, syncErr
}

// DefaultAppTemplateRepoBranch is the branch of the app templates repository a cluster reads when
// it names none: release/4.0.1 holds the templates of the 4.0.1 configurator types (the app's
// monitor mode declares its configurator, no prov-app-configurator), main those of 3.1.
const DefaultAppTemplateRepoBranch = "release/4.0.1"

// ErrAppTemplateRepoNotConfigured means the cluster simply has no
// prov-app-template-repo set — a valid state (local/shared templates only),
// not a sync failure.
var ErrAppTemplateRepoNotConfigured = errors.New("no git repo configured")

func (conf *Config) ResolveAppTemplateRepoCacheDir() (string, error) {
	if strings.TrimSpace(conf.ProvAppTemplateRepo) == "" {
		return "", ErrAppTemplateRepoNotConfigured
	}
	branch := strings.TrimSpace(conf.ProvAppTemplateRepoBranch)
	if branch == "" {
		branch = DefaultAppTemplateRepoBranch
	}
	sum := md5.Sum([]byte(strings.TrimSpace(conf.ProvAppTemplateRepo) + "::" + branch))
	key := fmt.Sprintf("%x", sum)
	return filepath.Join(conf.WorkingDir, ".templates", "repos", "apps", key), nil
}

// appTemplateRepoCacheLocks is the single lock domain (keyed by repoDir) for
// every reader and writer of an app-template repo cache directory. Must stay
// the only lock guarding these directories — a second independent lock (as
// cluster/cluster_app.go used to have) lets a writer rename/delete the dir
// out from under a reader that isn't using this registry. Forced refreshes
// are never debounced/skipped here: forceRefresh=true means fetch from
// source now, full stop.
var appTemplateRepoCacheLocks sync.Map // map[string]*sync.RWMutex

func appTemplateRepoRWLock(repoDir string) *sync.RWMutex {
	v, _ := appTemplateRepoCacheLocks.LoadOrStore(repoDir, &sync.RWMutex{})
	return v.(*sync.RWMutex)
}

// LockAppTemplateRepoWrite exclusively locks repoDir for cloning/recloning.
// Call the returned func to release.
func LockAppTemplateRepoWrite(repoDir string) func() {
	mu := appTemplateRepoRWLock(repoDir)
	mu.Lock()
	return mu.Unlock
}

// LockAppTemplateRepoRead takes a shared read lock on repoDir: many readers
// at once, never alongside a writer. Call the returned func to release.
func LockAppTemplateRepoRead(repoDir string) func() {
	mu := appTemplateRepoRWLock(repoDir)
	mu.RLock()
	return mu.RUnlock
}

func (conf *Config) SyncAppTemplateRepoCache(forceRefresh bool) (string, error) {
	repoDir, err := conf.ResolveAppTemplateRepoCacheDir()
	if err != nil {
		return "", err
	}

	unlock := LockAppTemplateRepoWrite(repoDir)
	defer unlock()

	branch := strings.TrimSpace(conf.ProvAppTemplateRepoBranch)
	if branch == "" {
		branch = DefaultAppTemplateRepoBranch
	}

	timeout := conf.ProvAppTemplateRepoTimeout
	if timeout == 0 {
		timeout = conf.Timeout
	}
	if timeout <= 0 {
		timeout = 30
	}

	cloneRepo := func(targetDir string) error {
		if err := os.MkdirAll(filepath.Dir(targetDir), 0750); err != nil {
			return err
		}
		cloneOpt := &git.CloneOptions{
			URL:           strings.TrimSpace(conf.ProvAppTemplateRepo),
			ReferenceName: plumbing.NewBranchReferenceName(branch),
			SingleBranch:  true,
			Depth:         1,
		}
		gitpass := conf.GetDecryptedPassword("App Template Repo Pass", conf.ProvAppTemplateRepoPassword)
		if gitpass != "" {
			user := strings.TrimSpace(conf.ProvAppTemplateRepoUser)
			if user == "" {
				user = "git"
			}
			cloneOpt.Auth = &git_https.BasicAuth{Username: user, Password: gitpass}
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout)*time.Second)
		defer cancel()
		cloneOpt.Progress = nil
		_, cloneErr := git.PlainCloneContext(ctx, targetDir, false, cloneOpt)
		return cloneErr
	}

	if _, statErr := os.Stat(repoDir); os.IsNotExist(statErr) {
		if err := cloneRepo(repoDir); err != nil {
			// go-git creates the target dir before fetching, so a failed clone
			// leaves an empty/partial one behind; clean it up or a later
			// non-forced call would trust it forever and never retry.
			_ = os.RemoveAll(repoDir)
			return repoDir, err
		}
		return repoDir, nil
	} else if statErr != nil {
		return repoDir, statErr
	} else if !isValidGitClone(repoDir) {
		// Broken/partial cache (or a non-git file some other caller left at
		// this path). Route through the forceRefresh tmp-clone-then-rename
		// path instead of deleting in place, so a failed recovery doesn't
		// destroy whatever was already there.
		forceRefresh = true
	}

	if !forceRefresh {
		return repoDir, nil
	}

	tmpDir := fmt.Sprintf("%s.refresh.%d", repoDir, time.Now().UnixNano())
	if err := os.RemoveAll(tmpDir); err != nil {
		return repoDir, err
	}
	if err := cloneRepo(tmpDir); err != nil {
		_ = os.RemoveAll(tmpDir)
		return repoDir, err
	}

	backupDir := fmt.Sprintf("%s.stale.%d", repoDir, time.Now().UnixNano())
	if err := os.Rename(repoDir, backupDir); err != nil {
		_ = os.RemoveAll(tmpDir)
		return repoDir, err
	}
	if err := os.Rename(tmpDir, repoDir); err != nil {
		_ = os.Rename(backupDir, repoDir)
		_ = os.RemoveAll(tmpDir)
		return repoDir, err
	}
	_ = os.RemoveAll(backupDir)

	return repoDir, nil
}

// AppTemplateRepoNeedsClone: an app template repository is configured and has never been read
// into its cache (no valid clone yet): reading it would clone it now, over the network. A reader
// that must not wait on that (a question to the assistant) skips it.
func (conf *Config) AppTemplateRepoNeedsClone() bool {
	dir, err := conf.ResolveAppTemplateRepoCacheDir()
	return err == nil && !isValidGitClone(dir)
}

// isValidGitClone reports whether dir holds a usable git clone (as opposed to
// an empty/partial directory left behind by an interrupted or failed clone).
func isValidGitClone(dir string) bool {
	repo, err := git.PlainOpen(dir)
	if err != nil {
		return false
	}
	_, err = repo.Head()
	return err == nil
}

// keyAliases is GetKeyAliasMap built once, for the lookups done on every key at each load.
var keyAliases = GetKeyAliasMap()

// CanonicalKey is the current name of a configuration key: the key a legacy name (GetKeyAliasMap)
// stands for, or the key itself. The config maps keep a value under its current name only: a
// legacy name of a secret (rpluser for replication-credential) is not in the secret registry, so a
// value kept under it would be written in clear by the saves (F9).
func CanonicalKey(key string) string {
	if newName, ok := keyAliases[strings.ToLower(key)]; ok {
		return newName
	}
	return key
}

// IsAliasKey tells whether key is a legacy name of another key (GetKeyAliasMap).
func IsAliasKey(key string) bool {
	_, ok := keyAliases[strings.ToLower(key)]
	return ok
}

func GetKeyAliasMap() map[string]string {
	return map[string]string{
		//"old-name": "new-name",
		// "user": "db-servers-credential",
		//"api-user", "api-credential")
		"monitoring-config-rewrite":     "monitoring-save-config",
		"api-user":                      "api-credentials",
		"replication-master-connection": "replication-source-name",
		"master-connection":             "replication-source-name",
		"logfile":                       "log-file",
		"wait-kill":                     "switchover-wait-kill",
		"hosts":                         "db-servers-hosts",
		"hosts-tls-ca-cert":             "db-servers-tls-ca-cert",
		"hosts-tls-client-key":          "db-servers-tls-client-key",
		"hosts-tls-client-cert":         "db-servers-tls-client-cert",
		"connect-timeout":               "db-servers-connect-timeout",
		"rpluser":                       "replication-credential",
		"prefmaster":                    "db-servers-prefered-master",
		"ignore-servers":                "db-servers-ignored-hosts",
		"master-connect-retry":          "replication-master-connection-retry",
		"readonly":                      "failover-readonly-state",
		"mdbshardproxy-hosts":           "shardproxy-servers",
		"shardproxy-hosts":              "shardproxy-servers",
		"multimaster":                   "replication-multi-master",
		"multi-tier-slave":              "replication-multi-tier-slave",
		"pre-failover-script":           "failover-pre-script",
		"post-failover-script":          "failover-post-script",
		"rejoin-script":                 "autorejoin-script",
		"share-directory":               "monitoring-sharedir",
		"working-directory":             "monitoring-datadir",
		"interactive":                   "failover-mode",
		"failcount":                     "failover-falsepositive-ping-counter",
		"wait-write-query":              "switchover-wait-write-query",
		"wait-trx":                      "switchover-wait-trx",
		"gtidcheck":                     "switchover-at-equal-gtid",
		"maxdelay":                      "failover-max-slave-delay",
		"maxscale-host":                 "maxscale-servers",
		"api-credential":                "api-credentials",
		"backup-binlogs-method":         "binlog-copy-mode",
		"backup-binlogs-script":         "binlog-copy-script",
		"monitoring-erreur-log-length":  "monitoring-error-log-length",

		// log level aliases
		"log-file-level":            "log-level-file",
		"log-task-level":            "log-level-task",
		"log-sst-level":             "log-level-sst",
		"log-heartbeat-level":       "log-level-heartbeat",
		"log-sql-level":             "log-level-sql",
		"log-app-level":             "log-level-app",
		"log-writer-election-level": "log-level-writer-election",
		"log-git-level":             "log-level-git",
		"log-config-load-level":     "log-level-config-load",
		"log-backup-stream-level":   "log-level-backup-stream",
		"log-orchestrator-level":    "log-level-orchestrator",
		"log-topology-level":        "log-level-topology",
		"log-proxy-level":           "log-level-proxy",
		"log-graphite-level":        "log-level-graphite",
		"log-binlog-purge-level":    "log-level-binlog-purge",
		"log-restic-level":          "log-level-restic",
		"log-mailer-level":          "log-level-mailer",
		"log-support-level":         "log-level-support",
		"log-external-script-level": "log-level-external-script",
		"log-stats-level":           "log-level-stats",
		"log-fetch-errorlog-level":  "log-level-database-errors",
		"log-fetch-slowquery-level": "log-level-database-slowquery",
		"log-optimize-level":        "log-level-database-optimize",
		"log-fetch-auditlog-level":  "log-level-database-audit",
		"shardproxy-log-level":      "log-level-shardproxy",
		"maxscale-log-level":        "log-level-maxscale",
		"myproxy-log-level":         "log-level-myproxy",
		"haproxy-log-level":         "log-level-haproxy",
		"proxysql-log-level":        "log-level-proxysql",
		"proxyjanitor-log-level":    "log-level-proxyjanitor",
		"mysqlrouter-log-level":     "log-level-mysqlrouter",
		"sphinx-log-level":          "log-level-sphinx",
		"registry-consul-log-level": "log-level-registry-consul",
		"log-vault-level":           "log-level-vault",
		"backup-tty-share-path":     "tty-share-binary-path",

		// the scripts that ran after a database or proxy action: the post scripts of that action
		// (config/prov_action_scripts.go); a script set under one of these names keeps the
		// arguments it had, the credentials on the command line (ProvActionScriptLegacyKeysOf)
		"prov-db-bootstrap-script":    "prov-db-provision-post-script",
		"prov-db-cleanup-script":      "prov-db-unprovision-post-script",
		"prov-db-start-script":        "prov-db-start-post-script",
		"prov-db-stop-script":         "prov-db-stop-post-script",
		"prov-proxy-bootstrap-script": "prov-proxy-provision-post-script",
		"prov-proxy-cleanup-script":   "prov-proxy-unprovision-post-script",
		"prov-proxy-start-script":     "prov-proxy-start-post-script",
		"prov-proxy-stop-script":      "prov-proxy-stop-post-script",
	}
}
