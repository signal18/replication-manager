// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package cluster

import (
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc64"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/lib/pq"

	"github.com/go-mysql-org/go-mysql/replication"
	"github.com/go-sql-driver/mysql"
	"github.com/hpcloud/tail"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/gtid"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/s18log"
	"github.com/signal18/replication-manager/utils/splitdump"
	"github.com/signal18/replication-manager/utils/sqlmask"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/signal18/replication-manager/utils/version"
)

// ServerMonitor defines a server to monitor.
type ServerMonitor struct {
	// the binary log the flashback rejoin reset (positionAfterFlashback): WARN0364 until the server's next backup
	monitorPhase         atomic.Int32 // the phase of the check in flight (serverPhase*), read by CheckLate
	lastCheck            atomic.Int32 // the outcome of the last check that reached a verdict (serverCheck*): answeredLastCheck
	flashbackBinlogReset atomic.Pointer[flashbackBinlogReset]
	// the last binlog drop the flashback rejoin refused, with the guard that failed: WARN0365 for a day
	flashbackDropRefused atomic.Pointer[flashbackDropRefusal]
	// the last flashback rejoin stopped before RESET MASTER, its lost transactions not saved: ERR00141 for a day
	flashbackUnsaved atomic.Pointer[flashbackDropRefusal]
	// the prepared XA transactions the last check found (checkPreparedXA), nil when none: WARN0400 (#2554)
	preparedXA        atomic.Pointer[preparedXAFound]
	preparedXARunning atomic.Bool  // one check at a time per server
	preparedXAAttempt atomic.Int64 // unix nanoseconds of the last check started: the re-checks are paced on it
	// the divergence of a replica whose SQL thread stopped on a divergence error, nil when none:
	// ERR00150 and its one automatic reseed (CheckDivergedReplicas, #2556)
	divergence atomic.Pointer[replicaDivergence]
	// the last automatic reseed of this replica for a divergence, nil when none or re-armed: it
	// outlives the episode, so a divergence back after it is not reseeded again by itself
	divergenceLastReseed atomic.Pointer[divergenceReseed]

	legacyJobLoginAt int64               // unix time of the last legacy job body (OpenJobBody), read atomically; 0 never
	jobBodyAt        int64               // unix time of the last job body accepted from this server's jobs (OpenJobBody), read atomically; 0 never (WARN0324)
	jobsRunningSince time.Time           // when CheckJobsSilent first saw this server running on the active monitor (zero: not running); the tick only
	jobStream        atomic.Value        // jobStreamAuth: how the server's jobs script signs and checks its streams (OpenJobBody)
	jobStreamRefused atomic.Value        // jobStreamRefusal: the last stream of this server's jobs refused by a receiver (WARN0277)
	jobsCheckSST     atomic.Pointer[SST] // the server's open jobs check receiver (SSTRunJobsCheckReceiver): one at a time
	jobLoginRefused  atomic.Value        // jobStreamRefusal: the last one-time job body of this server refused once decrypted (ERR00120)
	jobLogRefused    atomic.Value        // jobStreamRefusal: the last log body of this server's jobs refused (write-log, WARN0158)
	// unix time the current jobs script was sent to this server while its script posted legacy
	// job bodies (UpgradeJobsScript); 0 none, or once its jobs called through
	// replication-manager-cli (JobsCliCalled) or the older script was seen again (ERR00155)
	jobsLegacyUpgradeAt atomic.Int64

	// the binlog dump threads last logged as not arming this server, no master being known (#2508);
	// written by the topology discovery under the cluster lock
	hintedBinlogDumpThreads int

	Id                          string                   `json:"id" groups:"apps"` //Unique name given by cluster & crc64(URL) used by test to provision
	Name                        string                   `json:"name" groups:"apps"`
	Domain                      string                   `json:"domain" groups:"apps""` // Use to store orchestrator CNI domain .<cluster_name>.svc.<cluster_name>
	ServiceName                 string                   `json:"serviceName"`
	SourceClusterName           string                   `json:"sourceClusterName" groups:"apps"` //Used to idenfied server added from other clusters linked with multi source
	FiltersDiffer               string                   `json:"filtersDiffer,omitempty"`         // the filters that differ from the master's (srv_filters.go), "" none
	Conn                        *sqlx.DB                 `json:"-"`
	freezeLock                  *lockSession             `json:"-"` // the session holding FLUSH TABLES WITH READ LOCK (FreezeWithReadLock)
	freezeGen                   uint64                   `json:"-"` // counts UnfreezeReadLock calls: a freeze released while it was taken is let go
	freezeMu                    sync.Mutex               `json:"-"` // guards freezeLock and freezeGen, never held across a statement
	User                        string                   `json:"user"`
	Pass                        string                   `json:"-"`
	URL                         string                   `json:"url" groups:"apps"`
	DSN                         string                   `json:"-"`
	extraPortFallback           monitorExtraPortFallback `json:"-"`           // DSN on Port when the monitoring uses db-servers-monitor-extra-port, and its fallback (#2150)
	poolPort                    string                   `json:"-"`           // port the global pool Conn was opened on, written by Ping (#2150)
	MonitorPort                 string                   `json:"monitorPort"` // port of repman's last monitoring connection: the extra port, or Port when unset or in fallback (#2150)
	Host                        string                   `json:"host" groups:"apps"`
	HostCnf                     string                   `json:"hostCnf"` // the entry of db-servers-hosts this server was made from (the GUI tells a system config server by it)
	Port                        string                   `json:"port" groups:"apps"`
	TunnelPort                  string                   `json:"tunnelPort"`
	IP                          string                   `json:"ip"`
	Strict                      string                   `json:"strict"`
	ServerID                    uint64                   `json:"serverId"`
	HashUUID                    uint64                   `json:"hashUUID"`
	DomainID                    uint64                   `json:"domainId"`
	GTIDBinlogPos               *gtid.List               `json:"gtidBinlogPos"`
	CurrentGtid                 *gtid.List               `json:"currentGtid"`
	SlaveGtid                   *gtid.List               `json:"slaveGtid"`
	IOGtid                      *gtid.List               `json:"ioGtid"`
	FailoverIOGtid              *gtid.List               `json:"failoverIoGtid"`
	GTIDExecuted                string                   `json:"gtidExecuted"`
	ReadOnly                    string                   `json:"readOnly"`
	State                       string                   `json:"state"`
	PrevState                   string                   `json:"prevState"`
	FailCount                   int                      `json:"failCount"`
	FailSuspectHeartbeat        int64                    `json:"failSuspectHeartbeat"`
	ClusterGroup                *Cluster                 `json:"-"` //avoid recusive json
	BinaryLogFile               string                   `json:"binaryLogFile"`
	BinaryLogFilePrevious       string                   `json:"binaryLogFilePrevious"`
	BinaryLogPos                string                   `json:"binaryLogPos"`
	FailoverMasterLogFile       string                   `json:"failoverMasterLogFile"`
	FailoverMasterLogPos        string                   `json:"failoverMasterLogPos"`
	FailoverSemiSyncSlaveStatus bool                     `json:"failoverSemiSyncSlaveStatus"`
	Process                     *os.Process              `json:"process" swaggerignore:"true"`
	SemiSyncMasterStatus        bool                     `json:"semiSyncMasterStatus"`
	SemiSyncSlaveStatus         bool                     `json:"semiSyncSlaveStatus"`
	HaveSSHError                bool                     `json:"HaveSshError"`

	// JobsCliError: why the on-premise jobs cannot run on the host (no replication-manager-cli
	// there and none could be copied: another OS or architecture, permissions, space, noexec), ""
	// when they can (ensureJobsCliViaSSH). JobsCliVersion: the CLI version the jobs last called with.
	JobsCliError   string `json:"jobsCliError"`
	JobsCliVersion string `json:"jobsCliVersion"`
	jobsCliMu      sync.Mutex
	// written by the API handlers and the SSH job runner, copied to the two fields above by
	// the tick (CheckJobsCli), which alone writes them
	jobsCliVersion atomic.Pointer[string]
	jobsCliError   atomic.Pointer[string]
	jobsCliErr     error
	jobsCliErrAt   time.Time
	// jobsUpgradeDeferred: the CLI version ("none" without one) the jobs asked for their script
	// upgrade with, when it was deferred (DeferJobsUpgrade); nil when not deferred
	jobsUpgradeDeferred atomic.Pointer[string]

	HaveHealthyReplica       bool              `json:"HaveHealthyReplica"`
	HaveEventScheduler       bool              `json:"eventScheduler"`
	HaveSemiSync             bool              `json:"haveSemiSync"`
	HaveInnodbTrxCommit      bool              `json:"haveInnodbTrxCommit"`
	HaveChecksum             bool              `json:"haveInnodbChecksum"`
	HaveLogGeneral           bool              `json:"haveLogGeneral"`
	HaveBinlog               bool              `json:"haveBinlog"`
	HaveBinlogSync           bool              `json:"haveBinLogSync"`
	HaveBinlogRow            bool              `json:"haveBinlogRow"`
	HaveBinlogMixed          bool              `json:"haveBinlogMixed"`
	HaveBinlogStatement      bool              `json:"haveBinlogStatement"`
	HaveBinlogAnnotate       bool              `json:"haveBinlogAnnotate"`
	HaveBinlogSlowqueries    bool              `json:"haveBinlogSlowqueries"`
	HaveBinlogCompress       bool              `json:"haveBinlogCompress"`
	HaveBinlogSlaveUpdates   bool              `json:"HaveBinlogSlaveUpdates"`
	HaveGtidStrictMode       bool              `json:"haveGtidStrictMode"`
	HaveMySQLGTID            bool              `json:"haveMysqlGtid"`
	HaveMariaDBGTID          bool              `json:"haveMariadbGtid"`
	HaveSlowQueryLog         bool              `json:"haveSlowQueryLog"`
	HavePFSSlowQueryLog      bool              `json:"havePFSSlowQueryLog"`
	HaveMetaDataLocksLog     bool              `json:"haveMetaDataLocksLog"`
	HaveQueryResponseTimeLog bool              `json:"haveQueryResponseTimeLog"`
	HaveDiskMonitor          bool              `json:"haveDiskMonitor"`
	HaveSQLErrorLog          bool              `json:"haveSQLErrorLog"`
	HavePFS                  bool              `json:"havePFS"`
	HaveWsrep                bool              `json:"haveWsrep"`
	HaveReadOnly             bool              `json:"haveReadOnly"`
	HaveNoMasterOnStart      bool              `json:"haveNoMasterOnStart"`
	HaveSlaveIdempotent      bool              `json:"haveSlaveIdempotent"`
	HaveSlaveOptimistic      bool              `json:"haveSlaveOptimistic"`
	HaveSlaveSerialized      bool              `json:"haveSlaveSerialized"`
	HaveSlaveAggressive      bool              `json:"haveSlaveAggressive"`
	HaveSlaveMinimal         bool              `json:"haveSlaveMinimal"`
	HaveSlaveConservative    bool              `json:"haveSlaveConservative"`
	IsWsrepSync              bool              `json:"isWsrepSync"`
	IsWsrepDonor             bool              `json:"isWsrepDonor"`
	IsWsrepPrimary           bool              `json:"isWsrepPrimary"`
	IsMaxscale               bool              `json:"isMaxscale"`
	IsRelay                  bool              `json:"isRelay"`
	IsSlave                  bool              `json:"isSlave"`
	IsGroupReplicationSlave  bool              `json:"isGroupReplicationSlave"`
	IsGroupReplicationMaster bool              `json:"isGroupReplicationMaster"`
	IsVirtualMaster          bool              `json:"isVirtualMaster"`
	IsMaintenance            bool              `json:"isMaintenance"`
	IsCompute                bool              `json:"isCompute"` //Used to idenfied spider compute nide
	IsDelayed                bool              `json:"isDelayed"`
	IsFull                   bool              `json:"isFull"`
	IsConfigGen              bool              `json:"isConfigGen"`
	IsRunningJobs            bool              `json:"isRunningJobs"`
	IsDataDiverge            bool              `json:"isDataDiverge"`
	Ignored                  bool              `json:"ignored"`
	IgnoredRO                bool              `json:"ignoredRO"`
	Prefered                 bool              `json:"prefered"`
	PreferedBackup           bool              `json:"preferedBackup"`
	InCaptureMode            bool              `json:"inCaptureMode"`
	LongQueryTimeSaved       string            `json:"longQueryTimeSaved"`
	LongQueryTime            string            `json:"longQueryTime"`
	LogOutput                string            `json:"logOutput"`
	SlowQueryLog             string            `json:"slowQueryLog"`
	SlowQueryCapture         bool              `json:"slowQueryCapture"`
	BinlogDumpThreads        int               `json:"binlogDumpThreads"`
	MxsVersion               int               `json:"maxscaleVersion"`
	MxsHaveGtid              bool              `json:"maxscaleHaveGtid"`
	MxsServerName            string            `json:"maxscaleServerName"` //Unique server Name in maxscale conf
	MxsServerStatus          string            `json:"maxscaleServerStatus"`
	ProxysqlHostgroup        string            `json:"proxysqlHostgroup"`
	RelayLogSize             uint64            `json:"relayLogSize"`
	Replications             ReplicationList   `json:"replications"`         // every replication writing into this server: its native channels, then the CDC feeds (replication.go); filled by Refresh only
	LastSeenReplications     ReplicationList   `json:"lastSeenReplications"` // Replications when the server was last seen up
	ExternalReplicas         []ExternalReplica `json:"externalReplicas"`     // on the master: its replicas in other clusters (cluster_external_replica.go)
	CrossClusterLink         bool              `json:"crossClusterLink"`
	// ParentLinkStopped: the WARN0368 of this server (its link from its parent cluster stopped),
	// set by its cluster's check, so a parent's table shows the stopped link of its child's master
	ParentLinkStopped          string                `json:"parentLinkStopped,omitempty"` // a replication link between two clusters (parent and child), whatever its plugin (cluster_external_replica.go)
	MasterStatus               dbhelper.MasterStatus `json:"masterStatus"`
	SlaveStatus                *dbhelper.SlaveStatus `json:"-"`
	ReplicationSourceName      string                `json:"replicationSourceName"`
	DBVersion                  *version.Version      `json:"dbVersion"`
	Version                    int                   `json:"-"`
	QPS                        int64                 `json:"qps"`
	ReplicationGroupCommitSize float64               `json:"replicationGroupCommitSize"` // avg binlog group commit size over the last tick (Binlog_commits / Binlog_group_commits deltas): the commit concurrency a slave can apply in parallel; 0 when no commit in the tick
	ReplicationParallelThreads int64                 `json:"replicationParallelThreads"` // slave_parallel_threads (MariaDB) / slave_parallel_workers (MySQL) as the server runs it -- the workers, to compare with the group commit size
	lastParallelModeEnforce    time.Time             `json:"-"`                          // last STOP/SET/START of slave_parallel_mode by CheckSlaveSettings (rate limit)

	// when the managed channel last received from its source and its heartbeat period, for
	// the false-positive heartbeat check (#2208, srv_heartbeat.go)
	ReplicationLastReceivedAt     time.Time `json:"replicationLastReceivedAt"`
	ReplicationHeartbeatPeriod    float64   `json:"replicationHeartbeatPeriod"`
	replicationHeartbeatKnown     bool
	replicationReceivedHeartbeats int64
	replicationReceivedPosition   string
	replicationReceivedSource     string
	replicationReceivedMutex      sync.Mutex // the fields above: written by Refresh, read by the failover check
	// force-slave-heartbeat's last failure: read and written by CheckSlaveSettings only, on
	// the monitor goroutine, so outside replicationReceivedMutex
	heartbeatEnforceFailed       bool
	heartbeatEnforceFailedPeriod float64

	ReplicationHealth  string                  `json:"replicationHealth"`
	EventStatus        []dbhelper.Event        `json:"eventStatus"`
	FullProcessList    []dbhelper.Processlist  `json:"-"`
	Variables          *config.StringsMap      `json:"-"`
	GraphiteHost       published[string]       `json:"graphiteHost"` // this server's <host> in its mysql.<host>.* graphite series (graphiteHostname), for the dashboard graphs (#2063)
	PrevVariables      *config.StringsMap      `json:"-"`
	SensitiveVariables *config.StringsMap      `json:"-"`
	VariablesMap       *config.VariablesMap    `json:"-"`
	EngineInnoDB       *config.StringsMap      `json:"engineInnodb"`
	ErrorLog           s18log.HttpLog          `json:"-"`
	SqlErrorLog        s18log.HttpLog          `json:"-"`
	AuditLog           s18log.HttpLog          `json:"-"`
	SlowLog            s18log.SlowLog          `json:"-"`
	Status             *config.StringsMap      `json:"-"`
	PrevStatus         *config.StringsMap      `json:"-"`
	PFSQueries         *dbhelper.PFSQueriesMap `json:"-"` //PFS queries
	PFSInstruments     *config.StringsMap      `json:"pfsInstruments"`
	SlowPFSQueries     *dbhelper.PFSQueriesMap `json:"-"` //PFS queries from slow
	DictTables         *dbhelper.TablesMap     `json:"-"`
	// ColumnstoreDown: why ColumnStore serves no query at its last probe (checkColumnstoreEngine),
	// "" when it answers or is not there: ERR00142 while set
	ColumnstoreDown          string                      `json:"columnstoreDown,omitempty"`
	Tables                   []dbhelper.Table            `json:"-"`
	Disks                    []dbhelper.Disk             `json:"-"`
	Plugins                  *dbhelper.PluginsMap        `json:"-"`
	Users                    *dbhelper.GrantsMap         `json:"-"`
	MetaDataLocks            []dbhelper.MetaDataLock     `json:"-"`
	ErrorLogTailer           *tail.Tail                  `json:"-"`
	SlowLogTailer            *tail.Tail                  `json:"-"`
	SqlErrorLogTailer        *tail.Tail                  `json:"-"`
	AuditLogTailer           *tail.Tail                  `json:"-"`
	BinlogEventLog           s18log.BinlogEventLog       `json:"-"` // recent binlog QUERY events for security plugins
	binlogEventSyncer        *replication.BinlogSyncer   // persistent syncer for security event scanning
	binlogEventStreamer      *replication.BinlogStreamer // stream open on the current binlog file
	binlogEventFile          string                      // binlog filename the streamer is attached to
	binlogEventServerID      uint32                      // replica server-id leased for the open stream (pool, #1886)
	binlogEventRelease       func()                      // returns the lease to the pool
	binlogScanResets         int                         // hard resets of the event scanner stream in the current window (#1886)
	binlogScanFirstReset     time.Time                   // start of the reset window
	binlogScanLastReset      time.Time                   // last hard reset
	binlogScanBackoffUntil   time.Time                   // no reopen before this instant
	binlogScanBackoff        time.Duration               // backoff in force, for the state text
	MonitorTime              int64                       `json:"-"`
	PrevMonitorTime          int64                       `json:"-"`
	maxConn                  string                      `json:"maxConn"` // used to back max connection for failover
	Datadir                  string                      `json:"datadir"`
	SlapOSDatadir            string                      `json:"slaposDatadir"`
	PostgressDB              string                      `json:"postgressDB"`
	postgresDeclared         bool                        // the host entry names a database (host:port/database): a PostgreSQL instance, whatever the cluster topology
	TLSConfigUsed            string                      `json:"tlsConfigUsed"`      //used to track TLS config during key rotation
	LastTLSConfig            string                      `json:"lastTLSConfig"`      //used to track last working TLS config
	ForceTLSSkipVerify       bool                        `json:"forceTLSSkipVerify"` // auto-detected when server returns error 3159 (require_secure_transport=ON)
	SSTPort                  string                      `json:"sstPort"`            //used to send data to dbjobs
	Agent                    string                      `json:"agent"`              //used to provision service in orchestrator
	WorkingAgent             string                      `json:"workingAgent"`       //used to track on which agent the server is running
	workingAgentMu           sync.RWMutex                `json:"-"`
	BinaryLogFiles           *dbhelper.BinaryLogMetaMap  `json:"binaryLogFiles"`
	BinaryLogMetaToWrite     []string                    `json:"-"`
	BinaryLogMetaToRemove    []string                    `json:"-"`
	BinaryLogFilesCount      int                         `json:"binaryLogFilesCount"`
	BinaryLogFileOldest      string                      `json:"binaryLogFileOldest"`
	BinaryLogOldestTimestamp int64                       `json:"binaryLogOldestTimestamp"`
	BinaryLogPurgeBefore     int64                       `json:"binaryLogPurgeBefore"`
	MaxSlowQueryTimestamp    int64                       `json:"maxSlowQueryTimestamp"`
	WorkLoad                 *config.WorkLoadsMap        `json:"workLoad"`
	DBUConsumed              *DBUReading                 `json:"dbuConsumed"`
	// resourceSilentSince: since when the server is up without any sensor reading
	// (checkResourceSensorSilent)
	resourceSilentSince time.Time
	// Per-server consumed-vs-reference axis states (set by CheckResourceConsumed, checkState only,
	// no action). Over = consumed_axis >= ref x (1 - cap-safety-pct/100); under = consumed_axis <=
	// ref x (cap-shrink-pct/100); dead-band between = status quo. Config ref = THIS server's
	// resources (raise/shrink this server); plan ref = the cap. The cluster composes cap-up/down
	// from the *Plan* axes across servers (see Cluster.CheckResourceCapPlan).
	pgCapInFlight                   int32            // ApplyOpenSVCPGCapIfPending: one om3 call at a time, off the tick
	Wait                            *WaitReading     `json:"wait,omitempty"`                  // cgroup waits of the last sensor window (srv_wait.go)
	ResourceConsumedOverConfigAxes  []string         `json:"resourceConsumedOverConfigAxes"`  // saturates its config -> raise this server's resources
	ResourceConsumedUnderConfigAxes []string         `json:"resourceConsumedUnderConfigAxes"` // under-uses its config -> shrink this server's resources
	ResourceConsumedOverPlanAxes    []string         `json:"resourceConsumedOverPlanAxes"`    // hits the plan/cap -> contributes to cap-up
	ResourceConsumedUnderPlanAxes   []string         `json:"resourceConsumedUnderPlanAxes"`   // under the plan/cap -> allows cap-down (only if ALL servers are)
	BufferPoolMemGrowDue            bool             `json:"bufferPoolMemGrowDue"`            // memory GROW due from buffer-pool PRESSURE (Innodb_buffer_pool_wait_free sustained), NOT occupancy -- folded into the mem axis by CanScaleConfigInPlan(up)
	bufferPoolPressureSince         time.Time        // when continuous buffer-pool pressure began (zero = not under pressure); >= scale-up speed -> BufferPoolMemGrowDue
	DelayStat                       *ServerDelayStat `json:"delayStat"`
	SlaveVariables                  SlaveVariables   `json:"slaveVariables"`
	IsReseeding                     string           `json:"isReseeding"`
	ReplicationTags                 string           `json:"replicationTags"`
	JobResults                      *config.TasksMap `json:"jobResults"`
	streamTasks                     sync.Map         // task -> chan struct{} closed when the stream of a sidecar task ends (srv_job_postgres.go)
	pgJobsScriptSum                 string           // sha256 of the jobs script delivered to the PostgreSQL sidecar (srv_job_postgres.go)
	pgDDLLogSeen                    int64            // last id of the replicated DDL log seen on this subscriber (cluster_fail_postgres_logical.go)
	IsInSlowQueryCapture            bool
	IsInPFSQueryCapture             bool
	PFSLastSnapshot                 time.Time                   // timestamp of last periodic PFS digest snapshot flush
	PFSLastExplainPurge             time.Time                   // timestamp of last explain cache purge run
	PFSExplainCache                 map[string]PFSExplainRecord // digest → cached explain plan, keyed by digest hash
	PFSExplainCacheMu               sync.Mutex                  // protects PFSExplainCache against goroutine/monitor-loop races
	pfsExplainCancel                context.CancelFunc          // cancels any in-flight RunPFSExplainCapture goroutine
	InPurgingBinaryLog              bool
	IsBackingUpBinaryLog            bool
	IsRefreshingBinlog              bool
	IsRefreshingBinlogMeta          bool
	IsLoadingJobList                bool
	jobsAPIHousekeepingDone         bool // true after schema ensured + jobs table dropped in API mode
	NeedRefreshJobs                 bool
	lastJobsRefreshAttempt          time.Time
	lastReconcileAttempt            time.Time
	PointInTimeMeta                 backupmgr.PointInTimeMeta
	BinaryLogDir                    string
	BinaryLogName                   string
	DBDataDir                       string
	LastConfigUpdate                config.LastConfigUpdate `json:"lastConfigUpdate"`
	LastBackupMeta                  ServerBackupMeta        `json:"lastBackupMeta"`
	LastPhysicalRestoreMeta         *PhysicalRestoreMeta    `json:"lastPhysicalRestoreMeta,omitempty"`
	IsNeedPathCheck                 bool
	HasConfigPathChanged            bool
	HasConfigDiff                   bool                                 `json:"hasConfigDiff"`         // Indicates if there are differences between deployed and generated config
	IssuedBufferPoolBytes           int64                                `json:"issuedBufferPoolBytes"` // the innodb_buffer_pool_size a live memory resize actually SENT (SET GLOBAL); the in-flight gate compares the runtime with THIS, never with the configurator's latest wish (#1822); 0 = nothing issued
	DeployImageOverride             string                               `json:"-"`                     // set by a rolling restart: render the deployment with the image the service runs, not prov-db-image (#1861)
	DiskQuotaAbove                  *DiskQuotaAbove                      `json:"diskQuotaAbove"`        // tracked: the volume stays above the declared disk after a shrink the orchestrator ignored (WARN0221)
	DiskResizeRefused               *DiskResizeRefusal                   `json:"diskResizeRefused"`     // tracked: the last volume grow the orchestrator refused on this server (WARN0226), nil once one goes through
	PendingCgroupShrink             bool                                 `json:"-"`                     // a memory live-shrink lowered the buffer pool and is waiting for the async InnoDB resize to complete before shrinking the cgroup (anti-OOM)
	pendingK8sMemoryResize          atomic.Pointer[K8sMemoryResizeState] // a native Kubernetes Pod memory resize was requested and is awaiting kubelet confirmation (see cluster_resize_k8s.go); written from the resize-dispatch path, read/cleared from the monitor tick -- different goroutines, so atomic not a plain pointer (GetPendingK8sMemoryResize/SetPendingK8sMemoryResize below)
	eventSchema                     atomic.Pointer[EventSchema]          // the scheduled database events of the last schema scan (schema_events.go); written by the scan, read by the schema diff and the /schema/events view -- different goroutines, so atomic
	RestartNode                     string                               // RestartNode stores node parameter for restart container cookie; written and read under restartParamsMu (SetRestartParams/GetRestartParams): the API, the jobs refresh and the background restart write it from different goroutines
	RestartRid                      string                               // RestartRid stores rid parameter for restart container cookie; under restartParamsMu, like RestartNode
	restartParamsMu                 sync.Mutex                           // guards RestartNode and RestartRid
	jobMutex                        sync.Mutex                           // protects IsRunningJobs flag
	configGenMutex                  sync.Mutex                           // protects config generation operations
	dbLogMigrateMutex               sync.Mutex                           // serializes concurrent attempts at the lazy legacy->backup-backed fetched DB log migration
	dbLogMigrated                   atomic.Bool                          // set once a migration pass completes with no errors; left false to allow retry after a transient failure
	backupMetaMutex                 sync.Mutex                           // protects LastBackupMeta from concurrent Restic callback updates
	// why the last original could not be removed after its archive push (WARN0238), guarded by backupMetaMutex
	archiveRemoveOriginalRefusalLogical  archiveRemoveOriginalRefusal
	archiveRemoveOriginalRefusalPhysical archiveRemoveOriginalRefusal
	archiveRestoreMutex                  sync.Mutex // one fetch of an archived original at a time
	// a snapshot of the backup directory and a binlog copy into it never run together (#2091):
	// the snapshots in progress, the binlog copies in progress (beginSnapshot, beginBinlogCopy)
	snapshotsRunning            atomic.Int32
	binlogCopyRunning           atomic.Int32
	binlogCopies                binlogCopyQueue                    // the binlogs to copy into the backup directory, one worker (#2091)
	logTailersMu                sync.Mutex                         // guards the four log tailers while they are swapped or stopped
	released                    atomic.Bool                        // Release ran: the monitor left its cluster, its goroutines are stopped
	tunnelListener              net.Listener                       // the local end of the SSH tunnel, closed by Release
	rejoinInProgress            atomic.Bool                        // guards RejoinMaster re-entrancy so it runs async (a reseed can take hours/days; it must never block the monitor loop)
	reseedFromRejoin            atomic.Bool                        // set when a rejoin armed an ASYNC reseed; reconcileDeferredRejoinReseeds records finishRejoin from observed health once the reseed completes (IsReseeding clears), and RejoinMaster holds the one-shot while it is set
	rejoinReseedStart           atomic.Int64                       // unix-nanos when the rejoin armed its reseed; drives the generic "rejoin reseed in progress, started T" state (WARN0189) for methods without byte instrumentation
	reseedFailedAt              atomic.Int64                       // unix-nanos of the last reseed job that reported a failure (#1866): a reseed armed before it is reconciled as FAILED whatever the replica looks like
	reseedLastError             atomic.Value                       // string: the error of that failure
	lastReseedFailure           atomic.Pointer[reseedFailure]      // the last reseed or flashback of this server that stopped on an error, and why (#2557): WARN0410 until the next one is armed or the server replicates from the primary again
	lastFailedBackupRun         atomic.Pointer[config.Task]        // the last backup run of this server that ended without a valid artifact (#2557): WARN0366 with the failed logical jobs, until a backup of the server completes
	logicalRestorePosition      atomic.Pointer[splitdump.Metadata] // the replication position of the last mysqldump restored (its stream, or the splitdump metadata), read by the reseed to point the replica after the load (pointLogicalReseedReplica)
	reseedInfo                  atomic.Value                       // *ReseedProgress: the in-flight restore's backup (nil when idle) — for the progress state
	reseedBytes                 atomic.Int64                       // raw bytes streamed so far (compressed input; no decompression accounting yet)
	reseedTotal                 atomic.Int64                       // total compressed backup file size (0 = unknown)
	reseedStart                 atomic.Int64                       // unix-nanos the current restore started (for MB/s)
	reseedRateWindow            atomic.Value                       // []reseedRateSample: last few per-tick (bytes,time) samples, for a windowed "recent" rate distinct from the lifetime average (reseedBytes/reseedStart) — see restore_progress.go
	reseedPhase                 atomic.Value                       // string: one of the ReseedPhase* constants (restore_progress.go), physical reseed/flashback only; empty for paths that don't set it
	logicalReseedDispatching    atomic.Bool                        // claimed for the duration of an in-flight launchLogicalReseed call, so repeated StateProcessing ticks over the same open WARN0075 can't enter ProcessReseedLogical concurrently
	physicalJobDispatched       atomic.Bool                        // the physical reseed/flashback armed by SetInReseedBackup was dispatched (dispatchPhysicalJob): its backup is streamed once
	linkChangesMu               sync.Mutex                         // guards linkChanges: the links record, the refresh drops (#2093)
	linkChanges                 []linkChange                       // the replication links repman stopped, reset or repointed and that do not run again: WARN0252 (reseed), WARN0352 (srv_link_change.go)
	linkActionErrs              linkActionErrs                     // an operator's failed stop or start of a channel: WARN0373 (srv_operator_link.go)
	pendingTag                  pendingTagVars                     // the variables of a tag that changed, kept out of the delta until they converge (srv_cnf_pending_tag.go)
	logicalRestoreGate          atomic.Pointer[logicalRestoreGate] // the pause of a restore writing to the binlog, WARN0254 while paused (#2124)
	checksumWait                atomic.Pointer[string]             // what a table checksum waits for on this replica, WARN0086 while set (#2465)
	restoreKeptMu               sync.Mutex                         // guards restoreKept
	restoreKept                 []string                           // the tables the last logical restore kept as the server has them (MySQL refuses their DDL), WARN0280 while any
	logicalRestoreGatePurging   atomic.Bool                        // a binlog rotation of that restore is being handled
	dataDiskFreeBytes           atomic.Int64                       // the datadir file system's free space, as the jobs script last reported it (#2142)
	dataDiskFreeAt              atomic.Int64                       // unix seconds of that report
	restoreHoldsBinlogTotalSize atomic.Bool                        // a restore with the binary log on holds max_binlog_total_size at 2G on this server (#2124)
	// Lock ordering (to prevent deadlocks):
	// 1. Cluster.stateMutex (highest)
	// 2. ServerMonitor.stateMutex
	// 3. ServerMonitor.reseedMutex (lowest - leaf lock)
	//
	// NEVER hold reseedMutex while calling external functions; copy values under lock then release.
	reseedMutex              sync.Mutex // protects IsReseeding state from concurrent reseed operations
	resticReseedMutex        sync.Mutex // protects pendingResticReseed
	pendingResticReseed      *ResticReseedRequest
	resticReseedCleanupMutex sync.Mutex // protects resticReseedCleanup
	resticReseedCleanup      map[string]*ResticReseedCleanupEntry
	jobCancelMutex           sync.Mutex
	jobCancelEntries         map[string]*jobCancelEntry
	jobRefreshStateMutex     sync.RWMutex
}

// PFSExplainRecord is the on-disk structure for a cached query plan.
// One record per unique digest hash — written once, never overwritten,
// so the file grows only when new query templates appear.
type PFSExplainRecord struct {
	CapturedAt  string             `json:"capturedAt"`  // RFC3339 timestamp of first EXPLAIN
	Digest      string             `json:"digest"`      // PFS digest hash
	DigestText  string             `json:"digestText"`  // normalised template  e.g. SELECT * FROM t WHERE id = ?
	SampleQuery string             `json:"sampleQuery"` // concrete SQL instance used for EXPLAIN
	SchemaName  string             `json:"schemaName"`
	Plan        []dbhelper.Explain `json:"plan" swaggerignore:"true"` // rows returned by EXPLAIN
}

type ServerBackupMeta struct {
	Logical  *backupmgr.BackupMetadata `json:"logical"`
	Physical *backupmgr.BackupMetadata `json:"physical"`
}

type SlaveVariables struct {
	SlaveParallelMaxQueued int    `json:"slaveParallelMaxQueued"`
	SlaveParallelMode      string `json:"slaveParallelMode"`
	SlaveParallelThreads   int    `json:"slaveParallelThreads"`
	SlaveParallelWorkers   int    `json:"slaveParallelWorkers"`
	SlaveTypeConversions   string `json:"slaveTypeConversions"`
}

type serverList []*ServerMonitor

const (
	stateFailed      string = "Failed"
	stateMaster      string = "Master"
	stateSlave       string = "Slave"
	stateSlaveErr    string = "SlaveErr"
	stateSlaveLate   string = "SlaveLate"
	stateMaintenance string = "Maintenance"
	stateUnconn      string = "StandAlone"
	stateErrorAuth   string = "ErrorAuth"
	stateSuspect     string = "Suspect"
	stateShard       string = "Shard"
	stateProv        string = "Provision"
	stateMasterAlone string = "MasterAlone"
	stateRelay       string = "Relay"
	stateRelayErr    string = "RelayErr"
	stateRelayLate   string = "RelayLate"
	// an index link of a CDC child (cdc:index-<index>) in its child's servers table: a replica row
	// of its own, an index, not a server (replicationLinkState)
	stateSlaveIdx     string = "SlaveIdx"
	stateSlaveIdxErr  string = "SlaveIdxErr"
	stateSlaveIdxLate string = "SlaveIdxLate"
	stateWsrep        string = "Wsrep"
	stateWsrepDonor   string = "WsrepDonor"
	stateWsrepLate    string = "WsrepUnsync"
	stateProxyRunning string = "ProxyRunning"
	stateProxyDesync  string = "ProxyDesync"
	stateAppRunning   string = "AppRunning"
	stateAppWarning   string = "AppWarning"
)

const (
	ConstTLSNoConfig          string = ""
	ConstTLSOldConfig         string = "&tls=tlsconfigold"
	ConstTLSCurrentConfig     string = "&tls=tlsconfig"
	ConstTLSCurrentConfigName string = "tlsconfig"
	ConstTLSOldConfigName     string = "tlsconfigold"
	ConstTLSSkipVerify        string = "&tls=skip-verify"
)

/* Initializes a server object compute if spider node*/
func (cluster *Cluster) newServerMonitor(url string, user string, pass string, compute bool, domain string, source string) (*ServerMonitor, error) {
	var err error
	server := new(ServerMonitor)
	server.Tables = make([]dbhelper.Table, 0)
	server.HostCnf = url // store host from config file
	server.QPS = 0
	server.IsCompute = compute
	server.Domain = domain
	server.TLSConfigUsed = ConstTLSCurrentConfig
	server.ClusterGroup = cluster
	server.DBVersion, _ = version.NewMySQLVersion(serverVersionPlaceholder, "")
	server.Name, server.Port, server.PostgressDB = misc.SplitHostPortDB(url)
	if server.PostgressDB != "" {
		// host:port/database is the PostgreSQL form of a host entry: this server is opened
		// with the PostgreSQL driver even when the cluster declares no PostgreSQL replication
		// topology (a single instance monitored active-passive)
		server.postgresDeclared = true
		cluster.IsPostgres = true
	}
	if server.IsPostgreSQLHost() {
		// known before the first connection: until the real version is read, every check
		// keyed on the flavour must already take the PostgreSQL branch (the schema monitor
		// ran its MySQL query at start: column "engine" does not exist)
		server.DBVersion.Flavor = "PostgreSQL"
	}
	server.IsGroupReplicationSlave = false
	server.IsGroupReplicationMaster = false
	server.JobResults = config.NewTasksMap()
	server.LastBackupMeta.Physical = new(backupmgr.BackupMetadata)
	server.LastBackupMeta.Logical = new(backupmgr.BackupMetadata)
	server.BinaryLogMetaToWrite = make([]string, 0)
	server.BinaryLogMetaToRemove = make([]string, 0)
	server.SetNeedRefreshJobs(true)

	// Set source cluster name, set cluster name as source if not specified
	// This is needed to make check more simple
	if source != "" {
		server.SourceClusterName = source
	} else {
		server.SourceClusterName = cluster.Name
	}
	// The orchestrator service is the owning cluster's: a child's server that the parent
	// monitors (AddChildServers) is the child's service, never the parent's service of the same
	// short name (dev3: the child's db1 carried dev3/svc/db1, the parent master's service).
	server.ServiceName = server.SourceClusterName + "/svc/" + server.Name

	if server.Domain != "" {
		// server.Domain comes from GetDomain()/GetDomainHeadCluster()
		// (cluster_get.go), which already gates per orchestrator -- an empty
		// Domain here means "don't qualify this name". server.Port, not a
		// hardcoded "3306": a server can run on a non-default port, and it
		// was already parsed from the original url two lines above.
		url = server.Name + server.Domain + ":" + server.Port
	}
	var sid uint64
	//will be overide in Refresh with show variables server_id, used for provisionning configurator for server_id
	sid, err = strconv.ParseUint(strconv.FormatUint(crc64.Checksum([]byte(url), server.GetCluster().GetCrcTable()), 10), 10, 64)
	server.ServerID = sid
	server.Id = fmt.Sprintf("%s%d", "db", sid)

	// newServerList() (cluster_topo.go) rebuilds every *ServerMonitor from
	// scratch on a reload/config-set (not just startup), which would
	// otherwise silently drop a pending native Kubernetes resize in flight --
	// server.Id (just computed above) is deterministic and stable across the
	// recreation, so a pending resize tracked under it can be restored here.
	cluster.restorePendingK8sMemoryResize(server)

	if cluster.Conf.TunnelHost != "" {
		go server.Tunnel()
	}

	server.SetCredential(url, user, pass)
	server.ReplicationSourceName = cluster.Conf.MasterConn

	// Initiate sync.Map pointers
	server.Variables = config.NewStringsMap()
	server.SensitiveVariables = config.NewStringsMap()
	server.VariablesMap = config.NewVariablesMap()
	server.EngineInnoDB = config.NewStringsMap()
	server.Status = config.NewStringsMap()
	server.PrevStatus = config.NewStringsMap()
	server.PFSInstruments = config.NewStringsMap()
	server.PFSQueries = dbhelper.NewPFSQueriesMap()
	server.SlowPFSQueries = dbhelper.NewPFSQueriesMap()
	server.PFSExplainCache = make(map[string]PFSExplainRecord)
	server.DictTables = dbhelper.NewTablesMap()
	server.Plugins = dbhelper.NewPluginsMap()
	server.Users = dbhelper.NewGrantsMap()
	server.BinaryLogFiles = dbhelper.NewBinaryLogMetaMap()
	server.WorkLoad = config.NewWorkLoadsMap()

	server.HaveSemiSync = true
	server.HaveInnodbTrxCommit = true
	server.HaveChecksum = true
	server.HaveBinlogSync = true
	server.HaveBinlogRow = true
	server.HaveBinlogAnnotate = true
	server.HaveBinlogCompress = true
	server.HaveBinlogSlowqueries = true
	server.MxsHaveGtid = false
	// consider all nodes are maxscale to avoid sending command until discoverd
	server.IsRelay = false
	server.IsMaxscale = true
	server.IsDelayed = server.IsInDelayedHost()
	// NOTE: does this make sense to set the state to the same?
	server.SetPrevState(stateSuspect)
	server.SetState(stateSuspect)

	server.Datadir = cluster.Conf.WorkingDir + "/" + cluster.Name + "/" + server.Host + "_" + server.Port
	if _, err := os.Stat(server.Datadir); os.IsNotExist(err) {
		os.MkdirAll(server.Datadir, os.ModePerm)
		os.MkdirAll(server.Datadir+"/log", os.ModePerm)
		os.MkdirAll(server.Datadir+"/var", os.ModePerm)
		os.MkdirAll(server.Datadir+"/init", os.ModePerm)
	}

	server.InitLogTailers()

	// Prevent child cluster as prefered
	if server.SourceClusterName == cluster.Name {
		server.SetIgnored(cluster.IsInIgnoredHosts(server))
		server.SetIgnoredReadonly(cluster.IsInIgnoredReadonly(server))
		server.SetPreferedBackup(cluster.IsInPreferedBackupHosts(server))
		server.SetPrefered(cluster.IsInPreferedHosts(server))
		// Restore maintenance from durable membership (startup and config
		// reload both rebuild ServerMonitor here). Set the field directly
		// rather than calling SetMaintenance(): this is reconciliation, not a
		// new state transition, so it must not replay the state-change script.
		server.IsMaintenance = cluster.IsInMaintenanceHosts(server)
	} else {
		// Always ignore child cluster
		server.SetIgnored(true)
		server.SetIgnoredReadonly(true)
	}

	server.ReloadSaveInfosVariables()
	server.LoadPFSExplainCache()
	server.DelayStat = new(ServerDelayStat)
	server.DelayStat.ResetDelayStat()

	server.CurrentWorkLoad()
	server.WorkLoad.Set("max", server.WorkLoad.Get("current"))
	server.WorkLoad.Set("average", server.WorkLoad.Get("current"))

	/*if cluster.Conf.MasterSlavePgStream || cluster.Conf.MasterSlavePgLogical {
		server.Conn, err = sqlx.Open("postgres", server.DSN)
	} else {
		server.Conn, err = sqlx.Open("mysql", server.DSN)
	}*/

	// DB Configuration
	server.CheckNeedConfigFetch()
	server.SetConfigRefreshCookie()
	server.ReadVariablesFromConfigs()

	// Backup-related metadata
	go server.FetchLastBackupMetadata()

	// A config reload recreates this ServerMonitor; reload the last DBU reading
	// from the repman-level store so the DBU metric does not gap (the flapping).
	// No stored entry (server off / never pushed) leaves DBUConsumed nil.
	server.RestoreDBUConsumed()
	return server, err
}

// InitLogTailers (re)starts the four fetched-DB-log tailers, their watchers and
// fresh ring buffers. Tailers already running are stopped first, so a second call
// (ForgetInstance re-arms them on emptied files) never leaves the old ones behind.
func (server *ServerMonitor) InitLogTailers() {
	cluster := server.ClusterGroup

	server.StopLogTailers()
	server.ErrorLog = s18log.NewHttpLog(cluster.Conf.MonitorErrorLogLength)
	server.SlowLog = s18log.NewSlowLog(cluster.Conf.MonitorLongQueryLogLength)
	server.SqlErrorLog = s18log.NewHttpLog(cluster.Conf.MonitorSqlErrorLogLength)
	server.AuditLog = s18log.NewHttpLog(cluster.Conf.MonitorAuditLogLength)
	// Only allocate the ring buffer when binlog scanning is enabled; otherwise a
	// zero-length buffer still satisfies the API but wastes no heap per server.
	sz := 0
	if cluster.Conf.MonitorBinlogEvents {
		sz = cluster.Conf.MonitorBinlogEventLogLength
	}
	server.BinlogEventLog = s18log.NewBinlogEventLog(sz)
	server.startLogTailers()
}

// startLogTailers opens tail.Tail instances for the four fetched DB log
// files at their current canonical path (DBLogFilePath). Shared by
// InitLogTailers (first start) and RestartLogTailers (after a runtime
// location change).
func (server *ServerMonitor) startLogTailers() {
	cluster := server.ClusterGroup
	if server.released.Load() {
		return // the monitor left its cluster: nothing may follow its files any more
	}
	server.logTailersMu.Lock()
	defer server.logTailersMu.Unlock()

	var err error
	server.ErrorLogTailer, err = server.NewLogTailer("error")
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Cannot open error log tailer for %s: %s", server.URL, err)
	}
	server.SlowLogTailer, err = server.NewLogTailer("slow_query")
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Cannot open slow query log tailer for %s: %s", server.URL, err)
	}
	server.AuditLogTailer, err = server.NewLogTailer("audit")
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Cannot open audit log tailer for %s: %s", server.URL, err)
	}
	server.SqlErrorLogTailer, err = server.NewLogTailer("sql_error")
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Cannot open sql error log tailer for %s: %s", server.URL, err)
	}
	// each watcher reads the tailer it is given until that tailer stops (its Lines
	// channel closes): stopping the tailer is what ends the watcher
	if server.ErrorLogTailer != nil {
		go server.errorLogWatch(server.ErrorLogTailer)
	}
	if server.SlowLogTailer != nil {
		go server.slowLogWatch(server.SlowLogTailer)
	}
	if server.AuditLogTailer != nil {
		go server.auditLogWatch(server.AuditLogTailer)
	}
	if server.SqlErrorLogTailer != nil {
		go server.sqlErrorLogWatch(server.SqlErrorLogTailer)
	}
}

// RestartLogTailers stops the currently running fetched-DB-log tailers and
// starts fresh ones against the current canonical path for each log type.
//
// This is required after a runtime db-log-on-backup-storage change: the
// existing *tail.Tail instances keep following whatever path they were
// opened against and never notice a config change on their own -- tail's
// ReOpen only follows rotation of the SAME path (e.g. a lumberjack rotate),
// not a switch to a different path, so without this the tailers would keep
// reading the stale legacy/backup-backed file until repman restarts.
func (server *ServerMonitor) RestartLogTailers() {
	server.StopLogTailers()
	server.startLogTailers()
}

// NewLogTailer opens a tailer on the canonical path for one fetched DB log
// file. Size/backup-count rotation (when db-log-rotate is enabled) is owned
// entirely by the lumberjack-backed writer on the write path
// (SSTRunReceiverToDBLogFile, TABLE-mode slow-log export) -- including
// rotating an oversized pre-existing file on its very first write, so there
// is deliberately no separate startup-time size-rotation policy here.
//
// It does still prune old-style rotated files (log_<type>_<timestamp>.log),
// which predate the lumberjack-backed writer path and use a different
// naming scheme than lumberjack's own backups (log_<type>-<ts>.log) --
// lumberjack only ever manages its own scheme, so without this, any files
// left over in the old scheme would never be cleaned up by anything.
func (server *ServerMonitor) NewLogTailer(logtype string) (*tail.Tail, error) {
	cluster := server.ClusterGroup

	kind, ok := DBLogKindFromTailerType(logtype)
	if !ok {
		return nil, fmt.Errorf("unknown DB log tailer type %q", logtype)
	}
	logDir := server.DBLogDir()
	logName := "log_" + logtype
	logfile := server.DBLogFilePath(kind)

	// Always prune repman's own rotated DB-log history by age -- a perpetual
	// repman never lets its own log history grow unbounded. This is repman-side
	// housekeeping and is intentionally NOT gated by db-log-rotate (that flag
	// governs DB-node-side behavior; see #1667).
	misc.RemoveOldLogFiles(logDir, fmt.Sprintf("%s_", logName), cluster.Conf.DBLogRotateMaxAge, "20060102_150405")

	// Self-heal a runaway collected log (broken-deployment artifact) before we
	// attach the tailer, so we don't reopen/follow a multi-GB file.
	server.maybeSelfHealOversizedDBLog(logfile)

	if _, err := os.Stat(logfile); os.IsNotExist(err) {
		nofile, ferr := os.OpenFile(logfile, os.O_WRONLY|os.O_CREATE, 0600)
		if ferr == nil {
			nofile.Close()
		}
	}

	// Seek to end on open: follow only lines appended after startup. Without a
	// Location, hpcloud/tail starts at offset 0 and re-reads the ENTIRE file on
	// every repman start/restart -- re-parsing and re-fingerprinting every
	// historical line and re-flooding the in-memory buffer. On a large collected
	// log that is a pure-waste CPU spike. Standard tail -f semantics: the buffer
	// is a rolling recent window, so lines appended while repman was down are
	// intentionally skipped rather than re-processed.
	return tail.TailFile(logfile, tail.Config{Follow: true, ReOpen: true,
		Location: &tail.SeekInfo{Offset: 0, Whence: io.SeekEnd}})
}

// selfHealDBLogCeilingMB is the absolute size above which a repman-side
// collected DB log is treated as a runaway (a broken-deployment artifact --
// e.g. left behind by a pre-fix whole-file re-stream) and self-healed: moved
// aside, the disk reclaimed, a compressed sample kept for forensics. This is
// repman's OWN housekeeping and is deliberately independent of the
// db-log-rotate flag (which governs DB-node-side behavior, not this).
// A var, not a const, so tests can shrink it.
var selfHealDBLogCeilingMB int64 = 1024

// maybeSelfHealOversizedDBLog reclaims a runaway repman-side collected DB log.
// Safe only because the inflation root causes are fixed (the dbjob no longer
// re-streams the whole file, and the tailer no longer re-parses it on start),
// so the accumulated bulk is confirmed garbage rather than live evidence. It
// still preserves a compressed sample and raises WARN0208, so the remediation
// is recorded, not silent.
func (server *ServerMonitor) maybeSelfHealOversizedDBLog(logfile string) {
	cluster := server.ClusterGroup

	fi, err := os.Stat(logfile)
	if err != nil {
		return // missing/unreadable: nothing to heal
	}
	if fi.Size() <= selfHealDBLogCeilingMB*1024*1024 {
		return
	}
	// Don't race an in-flight SST receiver still appending to this exact file.
	if cluster.IsFileOpenForSSTReceive(logfile) {
		return
	}

	ts := time.Now().Format("20060102_150405")
	backup := strings.TrimSuffix(logfile, ".log") + "_oversize_" + ts + ".log"
	if err := os.Rename(logfile, backup); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Self-heal: rename of oversized DB log %s failed: %s", logfile, err)
		return
	}
	// Recreate an empty file immediately so the tailer attaches to a fresh log.
	if f, ferr := os.OpenFile(logfile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600); ferr == nil {
		f.Close()
	}

	humanSize := fmt.Sprintf("%.1fGB", float64(fi.Size())/(1024*1024*1024))
	gz := backup + ".gz"
	cluster.StateMachine.AddState("WARN0208", state.State{ErrType: "WARNING", ErrKey: "WARN0208", ErrDesc: fmt.Sprintf(clusterError["WARN0208"], logfile, humanSize, gz), ErrFrom: "MON", ServerUrl: server.URL})
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Self-heal: reclaimed runaway collected DB log %s (%s); compressing sample to %s", logfile, humanSize, gz)

	// Compress + remove the moved-aside copy in the background so startup isn't
	// blocked gzipping gigabytes; keep the .gz as forensic evidence.
	go func() {
		if err := gzipFileAndRemove(backup, gz); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Self-heal: gzip of %s failed: %s", backup, err)
		}
	}()
}

// gzipFileAndRemove gzips src into dst, then removes src on success.
func gzipFileAndRemove(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer out.Close()

	gw := gzip.NewWriter(out)
	if _, err := io.Copy(gw, in); err != nil {
		gw.Close()
		return err
	}
	if err := gw.Close(); err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
		return err
	}
	return os.Remove(src)
}

// IsActiveStagingServer reports whether server is the currently configured staging
// standalone for this cluster. cluster.Conf.StagingServerHost is the single source of
// truth for which server that is: SetStagingServer() is the only place that assigns
// cluster.StagingServer, and it always keeps StagingServerHost in sync with it. The live
// pointer itself is only populated once topology discovery has run (cluster_topo.go), so
// it can be nil right after a restart or briefly stale after staging-server-host changes
// via a live config reload - going straight to config avoids depending on it here.
func (cluster *Cluster) IsActiveStagingServer(server *ServerMonitor) bool {
	if !cluster.Conf.TopologyStaging {
		return false
	}

	stagingSrv := cluster.GetStagingServerFromConfig()
	return stagingSrv != nil && stagingSrv.Id == server.Id
}

func (server *ServerMonitor) Ping(wg *sync.WaitGroup) {
	cluster := server.ClusterGroup
	defer wg.Done()
	// the phase CheckLate reads when this check outlives its deadline: only the connect (bounded
	// by db-servers-connect-timeout) counts a failure, a late collection never does
	server.monitorPhase.Store(serverPhaseConnect)
	defer server.monitorPhase.Store(serverPhaseIdle)
	// the verdict of this check (serverCheck*), stored before the phase goes idle (defers run in
	// reverse); none when the check only opened the pool or was skipped: the last verdict stays
	verdict := serverCheckNone
	defer func() {
		if verdict != serverCheckNone {
			server.lastCheck.Store(verdict)
		}
	}()

	if cluster.vmaster != nil {
		if cluster.vmaster.ServerID == server.ServerID {
			server.IsVirtualMaster = true
		} else {
			server.IsVirtualMaster = false
		}
	}
	var conn *sqlx.DB
	var connPort string
	var err error
	switch cluster.Conf.CheckType {
	case "tcp":
		conn, connPort, err = server.getNewDBConnPort()
		server.MonitorPort = connPort
	case "agent":
		// bounded like a connect: the agent check is the ping of this check type
		agentClient := &http.Client{Timeout: time.Duration(cluster.Conf.Timeout) * time.Second}
		var resp *http.Response
		resp, err = agentClient.Get("http://" + server.Host + ":10001/check/")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode != 200 {
				// if 404, consider server down or agent killed. Don't initiate anything
				err = fmt.Errorf("HTTP Response Code Error: %d", resp.StatusCode)
			}
		}
	}

	// Split-brain simulator: force THIS health check to fail so the server is
	// detected down through the real Ping path — the one that drives master-
	// failure detection and majority failover. Hooking GetNewDBConn alone is
	// not enough: with CheckType != "tcp" it is never called, and monitoring
	// otherwise reuses the existing pooled connection, so the master keeps
	// looking alive. Applies to the whole-cluster db cut and the master-only cut.
	if cluster.IsDatabaseFailureSimulated() ||
		cluster.SimulatedOnFreezeDBAccess(server.URL) {
		if conn != nil {
			conn.Close()
			conn = nil
		}
		err = errors.New("split-brain simulation: server link down")
	}
	// A failed connect keeps no pool: every return of the failure branch below drops
	// conn, so a pool handed back with an error would stay open, one per server per tick.
	if err != nil && conn != nil {
		conn.Close()
		conn = nil
	}

	// Make sure we always have the updated config path status
	server.HasConfigPathChanged = server.HasConfigPathCookie()

	// manage IP based DNS may failed if backend server as changed IP  try to resolv it and recreate new DSN
	//server.SetCredential(server.URL, server.User, server.Pass)
	// Handle failure cases here
	if err != nil {
		verdict = serverCheckFailed
		// Copy the last known server states or they will be cleared at next monitoring loop
		if server.State != stateFailed {
			cluster.StateMachine.CopyOldStateFromUnknowServer(server.URL)
		}
		cluster.SetState("WARN0171", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["WARN0171"], server.URL, cluster.redactCredentialError(err, server.User)), ErrFrom: "MON", ServerUrl: server.URL})

		if driverErr, ok := err.(*mysql.MySQLError); ok {
			//	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral,LvlDbg, "Driver Error %s %d ", server.URL, driverErr.Number)

			// access denied
			if driverErr.Number == 1045 {
				server.SetState(stateErrorAuth)
				cluster.SetState("ERR00004", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00004"], server.URL, cluster.redactCredentialError(err, server.User)), ErrFrom: "SRV"})
				//if vault and credential change, then repare
				server.CheckMonitoringCredentialsRotation()
				return
			} else {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Driver Error %s %d ", server.URL, driverErr.Number)
			}
		}
		if err != sql.ErrNoRows {
			server.FailCount++
			if cluster.master == nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Master not defined")
			}
			if cluster.GetMaster() != nil && server.URL == cluster.GetMaster().URL && server.GetCluster().GetTopology() != config.TopoUnknown {
				server.FailSuspectHeartbeat = cluster.StateMachine.GetHeartbeats()
				if cluster.GetMaster() != nil && cluster.GetMaster().FailCount <= cluster.Conf.MaxFail {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Master Failure detected! Retry %d/%d", cluster.GetMaster().FailCount, cluster.Conf.MaxFail)
				}
				if server.FailCount >= cluster.Conf.MaxFail {
					if server.FailCount == cluster.Conf.MaxFail {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Declaring db master as failed %s", server.URL)
					}
					cluster.GetMaster().SetState(stateFailed)
					server.DelWaitStopCookie()
					server.DelUnprovisionCookie()
					server.SetConfigRefreshCookie()
				} else {
					cluster.GetMaster().SetState(stateSuspect)

				}
			} else {
				// not the master or a virtual master
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Failure detection of no master FailCount %d MaxFail %d", server.FailCount, cluster.Conf.MaxFail)
				if server.FailCount >= cluster.Conf.MaxFail && server.GetCluster().GetTopology() != config.TopoUnknown {
					if server.FailCount == cluster.Conf.MaxFail {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Declaring replica %s as failed", server.URL)
						server.SetState(stateFailed)
						server.DelWaitStopCookie()
						server.DelUnprovisionCookie()
						server.SetConfigRefreshCookie()

						// if wsrep could enter here but still server is not a slave
						// Remove from slave list if exists
						if server.Replications != nil && cluster.slaves != nil {
							server.LastSeenReplications = server.Replications
							server.delete(&cluster.slaves)
						}
						server.Replications = nil
					}
				} else {
					server.SetState(stateSuspect)
					////////
				}
			}
		}
		// Send alert if state has changed
		if server.PrevState != server.State {
			//if cluster.Conf.Verbose {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Server %s state changed from %s to %s", server.URL, server.PrevState, server.State)
			if server.State != stateSuspect {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ALERT", "Server %s state changed from %s to %s", server.URL, server.PrevState, server.State)
				cluster.backendStateChangeProxies()
				server.SendAlert()
				server.ProcessFailedSlave()
			}
		}
		if server.PrevState != server.State {
			server.SetPrevState(server.State)
		}
		return
	}

	// From here we have a new connection: what follows is the collection
	server.monitorPhase.Store(serverPhaseCollect)

	// Down-to-up transition: server.State here still reflects the previous
	// tick (nothing below has mutated it yet), so IsDown() correctly means
	// "was down a moment ago, and this Ping() just got a working
	// connection" -- see refreshResolvedIP's doc comment for why this is
	// exactly the transition that matters.
	if cluster.Conf.MonitoringResolveServerIP && server.IsDown() {
		server.refreshResolvedIP()
	}

	//Without topology we should never declare a server failed
	if (server.State == stateErrorAuth || server.State == stateFailed) && server.GetCluster().GetTopology() == config.TopoUnknown && server.PrevState != stateSuspect {
		server.SetState(stateSuspect)
	}

	// For orchestrator to trigger a start via tracking state URL
	if server.PrevState == stateFailed {
		server.DelWaitStartCookie()
		server.DelRestartCookie()
		server.DelReprovisionCookie()
	}

	// reaffect a global DB pool object if we never get it , ex dynamic seeding
	if server.Conn == nil {
		server.Conn = conn
		server.poolPort = connPort
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Assigning a global connection on server %s", server.URL)
		return
	}
	// The monitoring port changed: this connection becomes the global pool, not closed
	// below (#2150).
	movedPool := server.moveGlobalPool(conn, connPort)
	// We will leave when in failover to avoid refreshing variables and status
	if cluster.StateMachine.IsInFailover() {
		// the ping pool is not kept here: closed, else one pool LEAKED per server per tick
		// for as long as the failover state lasts; a provisioning holds it for its whole
		// run, a serialized Galera one for minutes: 1001 connections from repman, then
		// "Too many connections" (1040) on every node (dev3 galera-sst 2026-10-10)
		if conn != nil && conn != server.Conn {
			conn.Close()
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Inside failover, skiping refresh")
		return
	}
	err = server.Refresh()
	if err != nil {
		// reaffect a global DB pool object if we never get it , ex dynamic seeding: the
		// ping pool connects while the global one failed (a restarted node). The pool it
		// replaces is closed, after a grace period for the queries still running on it,
		// else it leaked at every refresh failure.
		if old := server.Conn; old != nil && old != conn {
			go func() {
				time.Sleep(replacedPoolGrace)
				old.Close()
			}()
		}
		server.Conn = conn
		server.poolPort = connPort
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Server refresh failed but ping connect %s", err)
		verdict = serverCheckFailed
		return
	}
	verdict = serverCheckRead

	if !movedPool {
		defer conn.Close()
	}

	// Reset FailCount
	if (server.State != stateFailed && server.State != stateErrorAuth && server.State != stateSuspect) && (server.FailCount > 0) /*&& (((cluster.StateMachine.GetHeartbeats() - server.FailSuspectHeartbeat) * cluster.Conf.MonitoringTicker) > cluster.Conf.FailResetTime)*/ {
		server.FailCount = 0
		server.FailSuspectHeartbeat = 0
	}
	//	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral,LvlInfo, "niac %s: %s", server.URL, server.DBVersion)
	var ss dbhelper.SlaveStatus
	ss, _, errss := server.ReplicationLink().Status()
	// We have no replicatieon can this be the old master
	//  1617 is no multi source channel found
	noChannel := false
	if errss != nil {
		if strings.Contains(errss.Error(), "1617") || strings.Contains(errss.Error(), "3074") {
			// This is a special case when using muti source there is a error instead of empty resultset when no replication is defined on channel
			//	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral,LvlInfo, " server: %s replication no channel err 1617 %s ", server.URL, errss)
			noChannel = true
		}
	}
	if errss == sql.ErrNoRows || noChannel {
		// If we have no replication channel found
		// This is either a master or a standalone server
		isStagingServer := cluster.IsActiveStagingServer(server)

		// stateSuspect intentionally excluded — enabling it would cause false standalone
		// detection during network glitches (ab0e92ba0, Aug 2021). 2-node clusters
		// without arbitrator cannot auto-recover after restart. Use an arbitrator.
		// See: https://docs.signal18.io/faq/topology-deployment#15-4-2
		if server.PrevState == stateFailed || server.PrevState == stateErrorAuth {
			// If we reached this stage with a previously failed server, reintroduce it as unconnected server.master
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "State changed, init failed server %s as unconnected", server.URL)

			// if the config is read only and we are not in a wsrep cluster and node is not staging server
			if !cluster.Conf.ActivePassive && cluster.Conf.ReadOnly && !server.HaveWsrep && cluster.IsDiscovered() && !isStagingServer {
				//GetMaster abstract master for galera multi master and master slave
				if server.GetCluster().GetMaster() != nil {
					if cluster.Status == ConstMonitorActif && server.GetCluster().GetMaster().Id != server.Id && !server.IsIgnoredReadonly() && !cluster.IsInFailover() {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Setting Read Only on unconnected server %s as active monitor and other master is discovered", server.URL)
						server.SetReadOnly()
					} else if cluster.Status == ConstMonitorStandby && cluster.Conf.Arbitration && !server.IsIgnoredReadonly() && !cluster.IsInFailover() {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Setting Read Only on unconnected server %s as a standby monitor ", server.URL)
						server.SetReadOnly()
					}
				}
			}

			server.SetConfigRefreshCookie() // set cookie to refresh config

			if cluster.GetTopology() != config.TopoMultiMasterWsrep || cluster.GetTopology() != config.TopoMultiMasterGrouprep {
				if server.IsGroupReplicationSlave {
					server.SetState(stateSlave)
				} else {
					server.SetState(stateUnconn)
				}
			}
			server.FailCount = 0
			// back after a failure: a new event, owed its rejoin attempt (#2226)
			cluster.forgetRejoinMarker(server.URL)
			cluster.backendStateChangeProxies()
			server.SendAlert()

			// Auto-rejoin is skipped for active-passive because the master is
			// designated by topology handling rather than elected from replication.
			// NOT during a split brain (gate on !IsSplitBrain — the DURABLE flag true on
			// BOTH sides): the rejoin (freeze -> capture db1's lost events -> CHANGE MASTER
			// db1->new master) must wait until the split RESOLVES. Running it mid-split
			// captures a point-in-time snapshot from the failover position while db1 is
			// still diverging (pseudo-GTID heartbeat) for the rest of the split, so the
			// capture comes back empty and the reslave then collides with the later tail
			// (SlaveErr). After resolve the active node (the former minority) rejoins with
			// db1's FINAL tail — non-empty capture, clean reslave.
			if cluster.Conf.Autorejoin && cluster.IsActive() && !cluster.hasDesignatedMaster() && !cluster.IsSplitBrain {
				// rejoin if not staging server
				if isStagingServer {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Preventing auto rejoin on staging server %s", server.URL)
				} else {
					// async: a reseed can run for hours/days; never block the monitor
					// loop. RejoinMaster's rejoinInProgress guard makes the spawn safe.
					go server.ReplicationLink().Rejoin()
				}
			} else {
				// Name the ACTUAL failing gate: this used to always print "Auto Rejoin
				// is disabled", which masked an IsSplitBrain race as a config problem.
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Rejoin of %s not triggered (autorejoin=%t active=%t splitbrain=%t)", server.URL, cluster.Conf.Autorejoin, cluster.IsActive(), cluster.IsSplitBrain)
				// No latch on a refused edge: a missed one-shot no longer matters.
				// The extra-master branch in TopologyDiscover re-evaluates EVERY tick
				// and drives the verdict-guarded rejoin (resurrected 3.0 dual-master
				// fix) — a refusal here just defers to the next topology pass. The
				// standby behaves as 2.x/3.0 always did: fence read-only, never rejoin.
			}

		} else if server.State != stateMaster && server.PrevState != stateUnconn && server.State == stateUnconn {
			// Master will never get discovery in topology if it does not get unconnected first it default to suspect

			if server.IsGroupReplicationSlave {
				server.SetState(stateSlave)
			} else {
				server.SetState(stateUnconn)
			}

			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "From state %s to unconnected and non leader on server %s", server.PrevState, server.URL)

			// if the config is read only and we are not in a wsrep cluster and node is not staging server
			if !cluster.Conf.ActivePassive && !cluster.hasDesignatedMaster() && cluster.Conf.ReadOnly && !server.HaveWsrep && cluster.IsDiscovered() && !server.IsIgnoredReadonly() && !cluster.IsInFailover() && !isStagingServer {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Setting Read Only on unconnected server: %s no master state and replication found", server.URL)
				server.SetReadOnly()
			}

			if server.State != stateSuspect {
				cluster.backendStateChangeProxies()
				server.SendAlert()
			}
		} else if server.GetCluster().GetMaster() != nil && server.GetCluster().GetMaster().Id != server.Id && server.PrevState == stateSuspect && !server.HaveWsrep && cluster.IsDiscovered() && !cluster.IsInFailover() {
			// a case of a standalone transite to suspect but never get to standalone back
			if server.IsGroupReplicationSlave {
				server.SetState(stateSlave)
			} else {
				server.SetState(stateUnconn)
			}
		} else if server.GetCluster().hasDesignatedMaster() {
			if server.PrevState == stateSuspect || (server.PrevState == stateMaintenance && !server.IsMaintenance) {
				// In active-passive, only the designated master returns to master;
				// other nodes stay unconnected until topology handling assigns them.
				if cluster.GetMaster() != nil && cluster.GetMaster().Id == server.Id {
					server.SetState(stateMaster)
				} else {
					server.SetState(stateUnconn)
				}
			} else if server.isDesignatedMasterShownUnconnected() {
				// Back from Failed (not Suspect): the previous tick re-introduced it as
				// unconnected and nothing designated it again -- the single-server block of
				// TopologyDiscover keeps its master pointer, so the lone PostgreSQL primary
				// of pg-active-passive and tamarin's db1 stayed "StandAlone" for good after
				// a 15 s DNS blip (2026-10-07, #1910). The designated master is the master.
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Server %s is the designated master of the active-passive topology, back from unconnected to master", server.URL)
				server.SetState(stateMaster)
			}
		} else if server.isMasterBackFromSuspect() {
			// The cluster's master answers again after failed checks, fewer than
			// failover-falsepositive-ping-counter (a name lookup timeout, a refused
			// connection): it is the master it was. Back to Master, its failure count reset,
			// nothing written on the server. Not SetMaster: the master did not change, no
			// master change time is recorded (the anchor of the rejoin guards). Before, only
			// the topology pass brought it back: it re-arms the active's master at every pass,
			// never a standby's (standbyDesignateMaster keeps the master it knows as it is),
			// nor the master of an active with no replica attached (no binlog dump thread). It
			// stayed Suspect for good, and every later blip added to the count it kept (#2544).
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Master %s answers again after %d failed check(s): back to Master, failure count reset", server.URL, server.FailCount)
			server.SetState(stateMaster)
			server.FailCount = 0
			server.FailSuspectHeartbeat = 0
		} else if server.State != stateMaster && server.PrevState == stateSlaveErr { // if not master and was slave error
			server.SetState(stateUnconn)
		} else if server.GetCluster().IsTopologyMasterSlave() && server.GetCluster().GetMaster() != nil && server.GetCluster().GetMaster().Id != server.Id && server.PrevState == stateSuspect && !server.HaveWsrep && !cluster.IsInFailover() {
			server.SetState(stateUnconn)
		}
	} else if cluster.IsActive() && errss == nil && (server.PrevState == stateFailed) {
		// Is Slave
		server.rejoinSlave(ss)
	}

	if server.PrevState != server.State {
		server.SetPrevState(server.State)
		if server.PrevState != stateSuspect {
			cluster.backendStateChangeProxies()
			server.SendAlert()
		}
	}
}

// isDesignatedMasterShownUnconnected: the server is the cluster's designated master (the
// lone server, or the active-passive vmaster), reachable, not in maintenance, and shows
// the unconnected (StandAlone) state a return from Failed leaves behind (#1910).
func (server *ServerMonitor) isDesignatedMasterShownUnconnected() bool {
	cluster := server.ClusterGroup
	if cluster == nil || !cluster.hasDesignatedMaster() {
		return false // the designated master exists in these topologies only
	}
	if server.State != stateUnconn || server.IsDown() || server.IsMaintenance {
		return false
	}
	m := cluster.GetMaster()
	return m != nil && m.Id == server.Id
}

// isMasterBackFromSuspect: the server is the cluster's master and is Suspect after failed checks
// (fewer than failover-falsepositive-ping-counter: a Failed master keeps its own path), and the
// check calling it read the server again with no channel of replication-source-name (#2544).
// Galera and group replication members are left out: their own checks and topology pass set
// their states. Never during a failover: the check skips its refresh then, and a failover
// started meanwhile (from the API) decides the states of the old and the new master itself.
func (server *ServerMonitor) isMasterBackFromSuspect() bool {
	cluster := server.ClusterGroup
	if cluster == nil || server.State != stateSuspect || server.HaveWsrep || server.IsGroupReplicationMaster || server.IsGroupReplicationSlave {
		return false
	}
	m := cluster.GetMaster()
	return m != nil && m.Id == server.Id && !cluster.IsInFailover()
}

func (server *ServerMonitor) ProcessFailedSlave() {
	cluster := server.ClusterGroup
	if server.State == stateSlaveErr {
		if cluster.Conf.ReplicationErrorScript != "" {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Calling replication error script")
			var out []byte
			out, err := exec.Command(cluster.Conf.ReplicationErrorScript, server.URL, server.PrevState, server.State).CombinedOutput()
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "%s", err)
			}
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Replication error script complete: %v", string(out))
		}
		if server.HasReplicationSQLThreadRunning() && cluster.Conf.ReplicationRestartOnSQLErrorMatch != "" {
			ss, err := server.GetSlaveStatus(server.ReplicationSourceName)
			if err != nil {
				return
			}
			matched, err := regexp.Match(cluster.Conf.ReplicationRestartOnSQLErrorMatch, []byte(ss.LastSQLError.String))
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Rexep failed replication-restart-on-sqlerror-match %s %s", cluster.Conf.ReplicationRestartOnSQLErrorMatch, err)
			} else if matched {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Rexep restart slave  %s  matching: %s", cluster.Conf.ReplicationRestartOnSQLErrorMatch, ss.LastSQLError.String)
				server.SkipReplicationEvent(LinkBySQLErrorRestart)
				server.ReplicationLink().Start(LinkBySQLErrorRestart)
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Skip event and restart slave on %s", server.URL)
			}
		}
	}
}

var start_time time.Time

// Refresh a server object
func (server *ServerMonitor) Refresh() error {
	cluster := server.ClusterGroup
	var err error

	cpu_usage_dt := int64(1)

	if server.Conn == nil {
		return errors.New("Connection is nil, server unreachable")
	}
	if server.Conn.Unsafe() == nil {
		//	server.State = stateFailed
		return errors.New("Connection is unsafe, server unreachable")
	}
	err = server.Conn.Ping()
	// Split-brain simulator: the health is delegated to the Go driver's pooled
	// connection, which auto-reconnects — so hooking only Ping() lets the server
	// flap Suspect->Master and never reach MaxFail. Fail this recovery ping too
	// while the cut is armed, so the server stays down consistently.
	if cluster.IsDatabaseFailureSimulated() ||
		cluster.SimulatedOnFreezeDBAccess(server.URL) {
		err = errors.New("split-brain simulation: server link down")
	}
	if err != nil {
		return err
	}
	server.CheckVersion()

	if cluster.Conf.MxsBinlogOn {
		var isMaxscale bool
		var mxsVersionNum int
		if cluster.MaxscaleUsesPinloki() {
			// pinloki doesn't recognize @@maxscale_version -- it echoes the
			// literal text back instead of erroring, which used to crash
			// MariaDBVersion() (nil regex match, unchecked index). Its own
			// self-ID is @@version_comment = "pinloki"; no numeric version
			// is available this way, so MxsVersion stays 0.
			isMaxscale = dbhelper.IsMaxscalePinloki(server.Conn)
		} else {
			mxsversion, _ := dbhelper.GetMaxscaleVersion(server.Conn)
			isMaxscale = mxsversion != ""
			mxsVersionNum = dbhelper.MariaDBVersion(mxsversion)
		}
		if isMaxscale {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Found Maxscale")
			server.IsMaxscale = true
			server.IsRelay = true
			server.MxsVersion = mxsVersionNum
			server.SetState(stateRelay)
		} else {
			server.IsMaxscale = false
		}
	} else {
		server.IsMaxscale = false
	}
	if !cluster.Conf.MxsBinlogOn || !server.IsMaxscale {
		// maxscale don't support show variables
		server.PrevMonitorTime = server.MonitorTime
		server.MonitorTime = time.Now().Unix()
		logs := ""
		server.DBVersion, logs, err = dbhelper.GetDBVersion(server.Conn)
		cluster.LogSQL(logs, err, server.URL, "Monitor", config.LvlDbg, "Could not get database version %s %s", server.URL, err)

		// the server's own variables read: its GTID_EXECUTED is the complete set (a MySQL/Percona 5.7+ variables table cuts it at
		// 1,024 characters) and is there only when this read completed, the one value server.Variables, GTIDExecuted, GTIDBinlogPos
		// and CurrentGtid are all made from
		vars, logs, err := dbhelper.GetServerVariables(server.Conn, server.DBVersion)
		gtidExecuted, gtidRead := vars["GTID_EXECUTED"]
		checkedGTID := server.DBVersion.IsMySQLOrPerconaGreater57() // the MySQL/Percona 5.7+ path: the only one whose GTID snapshot is published below
		if err == nil && server.DBVersion != nil && server.DBVersion.IsPostgreSQL() {
			if _, ok := vars["HOSTNAME"]; !ok {
				// PostgreSQL has no hostname setting: the graphite series of the server
				// (mysql.<hostname>.*) and the dashboard graphs key on it, so the monitored
				// name stands for it; without it every metric was named mysql..* and no
				// graph ever showed for a PostgreSQL server
				// uppercased like every value GetVariables returns (the graphs look up the
				// uppercased host: PG1-PG-LOGICAL-SVC-CLOUD18)
				vars["HOSTNAME"] = strings.ToUpper(server.Host)
			}
		}
		if !gtidRead && checkedGTID && server.GTIDBinlogPos != nil {
			// this read did not acquire a GTID set (it failed, or the row is missing): server.Variables, rebuilt below from what was read,
			// keeps the last set a read did acquire, the one the GTID fields hold, so the raw and the derived values agree. That
			// set is not fresh. With no such set (a first read that failed) the key stays absent: no empty set stands for it.
			vars["GTID_EXECUTED"] = server.GTIDExecuted
		}
		cluster.LogSQL(logs, err, server.URL, "Monitor", config.LvlDbg, "Could not get database variables %s %s", server.URL, err)
		if err != nil {
			// a read that failed keeps the last variables a read completed: replaced by what this one
			// delivered (nothing, or the rows before the failure), every check of the server read the
			// absent ones as OFF until the next read (log_bin OFF: the CDC source refused, ERR00130).
			// Their GTID_EXECUTED is the snapshot the GTID fields hold, as on the path above
			if v, ok := vars["GTID_EXECUTED"]; ok && !gtidRead {
				server.Variables.Set("GTID_EXECUTED", v)
			}
			return nil
		}
		server.Variables = config.FromNormalStringMap(server.Variables, vars)
		server.GraphiteHost.Store(server.graphiteHostname())

		if checkedGTID {
			// the GTID snapshot of a MySQL/Percona 5.7+ server (its set, the lists made from it and its UUID hash) is published here, with the
			// read that acquired it and not after the case-kept read below, so that a failure of that read leaves it consistent with
			// server.Variables. The other engines publish their GTID fields where they always did, after that read
			if gtidRead {
				server.setMySQLGTIDSnapshot(gtidExecuted, vars["SERVER_UUID"])
			} else {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "No GTID_EXECUTED read from %s: its GTID snapshot stays the previous one", server.URL)
			}
		}

		vars, _, err = dbhelper.GetServerVariablesCase(server.Conn, server.DBVersion, "LOWER")
		if err != nil {
			return nil // the last complete read stays, as for server.Variables above
		}
		server.SensitiveVariables = config.FromNormalStringMap(server.SensitiveVariables, vars)

		// Configurator config-diff / compliance tracking. Gated by prov-db-config,
		// the master switch for configurator config tracking: when the client turns
		// it off, the monitor does no per-tick variable diff, reconcile-drop, or
		// delta/agree work (T14 off-switch, F2 no monitor burden). SensitiveVariables
		// above stays ungated — DATADIR/PID_FILE/LOG_ERROR feed jobs regardless.
		if cluster.Conf.ProvDBConfig {
			runtimeChanged := server.VariablesMap.SetRuntimeValues(vars)

			// Once the DB actually runs the compliance value (Runtime == Config), a
			// previously agreed variable (03_agreed.cnf) has served its purpose — it
			// only existed to hold a value until the DB restarted with the compliance
			// value. Drop it so it stops showing as a pending diff. Operator-forced
			// preserves (PreservedSource != "") are never touched. Gated on a runtime
			// change: reconciliation can only appear when a runtime value moved, so the
			// steady state (runtime unchanged tick to tick) skips this walk entirely.
			if runtimeChanged > 0 {
				if dropped := server.VariablesMap.DropReconciledAgreed(); len(dropped) > 0 {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
						"Dropped %d reconciled agreed variable(s) on %s: %s", len(dropped), server.URL, strings.Join(dropped, ", "))
					if err := server.WritePreservedVariables(); err != nil {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
							"Failed to rewrite agreed variables after drop for %s: %s", server.URL, err)
					}
				}
			}

			// Update HasConfigDiff flag to indicate if there are differences between deployed and generated config
			server.HasConfigDiff = server.VariablesMap.HasDifferences()
			server.checkPreservedMemoryFitsContainer()

			// Check if deployed config file was reloaded externally
			// If so, re-read preserved variables to sync with any changes
			if server.VariablesMap.HasDeployedChanged() {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
					"Deployed config changed for %s, reloading preserved variables", server.URL)

				if err := server.ReadPreservedVariables(); err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
						"Failed to reload preserved variables for %s: %s", server.URL, err)
				}

				// Auto-agree value-differs deltas to the compliance value (opt-in,
				// prov-db-compliance-auto-agree — the DB-side counterpart of
				// prov-auto-update-compliance). Runs before the delta is (re)written so
				// agreed variables route to 03_agreed instead of 02_delta and the DB
				// adopts them on its next restart. Value-changes only; deprecated /
				// unknown drops are left for manual review (loose_ hides them, #1495).
				if cluster.Conf.ProvDBComplianceAutoAgree {
					// The variables the dynamic resize manages follow the container memory:
					// a value preserved at another size is released to the configurator
					// value, so no operator has to validate each resize.
					if released := server.VariablesMap.ReleaseDynamicResizeMemoryPreserved(); len(released) > 0 {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
							"Auto-agree released %d preserved memory variable(s) of %s to the configurator value (dynamic resize): %s", len(released), server.URL, strings.Join(released, ", "))
						if err := server.WritePreservedVariables(); err != nil {
							cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
								"Failed to write preserved variables after the release for %s: %s", server.URL, err)
						}
					}
					if agreed := server.VariablesMap.AutoAgreeValueDeltas(); len(agreed) > 0 {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
							"Auto-agreed %d value-differs delta(s) to compliance on %s: %s", len(agreed), server.URL, strings.Join(agreed, ", "))
						if err := server.WritePreservedVariables(); err != nil {
							cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
								"Failed to write agreed variables after auto-agree for %s: %s", server.URL, err)
						}
					}
				}

				// Refresh delta variables file whenever runtime values are updated
				// This ensures 02_delta.cnf stays in sync with current deployed state
				if err := server.WriteDeltaVariables(); err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
						"Failed to refresh delta variables for %s: %s", server.URL, err)
				}

				// Clear the flag after processing
				server.VariablesMap.ClearDeployedChanged()
			}
		}

		// Phase 2 of a live memory shrink: once the async buffer-pool resize has
		// completed, shrink the cgroup (no-op / single comparison otherwise).
		cluster.completePendingCgroupShrink(server)

		// Reconcile any pending native Kubernetes Pod memory resize (no-op /
		// single comparison when nothing is pending). Bounded, non-blocking:
		// see cluster_resize_k8s.go.
		cluster.completePendingK8sMemoryResize(server)

		if server.IsNeedPathCheck {
			server.CheckDBConfigPath()
		}

		if server.DBVersion.IsPostgreSQL() {
			// PostgreSQL's read_only: default_transaction_read_only, or the standby's recovery
			server.HaveReadOnly = server.HasReadOnly()
			server.ReadOnly = "OFF"
			if server.HaveReadOnly {
				server.ReadOnly = "ON"
			}
		}
		if !server.DBVersion.IsPostgreSQL() {
			server.Strict = server.Variables.Get("GTID_STRICT_MODE")
			server.HaveEventScheduler = server.HasEventScheduler()
			server.ReadOnly = server.Variables.Get("READ_ONLY")
			server.LongQueryTime = server.Variables.Get("LONG_QUERY_TIME")
			server.LogOutput = server.Variables.Get("LOG_OUTPUT")
			server.SlowQueryLog = server.Variables.Get("SLOW_QUERY_LOG")
			server.HaveReadOnly = server.HasReadOnly()
			server.HaveSlaveIdempotent = server.HasSlaveIndempotent()
			server.HaveSlaveOptimistic = server.HasSlaveParallelOptimistic()
			server.HaveSlaveSerialized = server.HasSlaveParallelSerialized()
			server.HaveSlaveAggressive = server.HasSlaveParallelAggressive()
			server.HaveSlaveMinimal = server.HasSlaveParallelMinimal()
			server.HaveSlaveConservative = server.HasSlaveParallelConservative()
			server.HaveBinlog = server.HasBinlog()
			server.HaveBinlogRow = server.HasBinlogRow()
			server.HaveBinlogMixed = server.HasBinlogMixed()
			server.HaveBinlogStatement = server.HasBinlogStatement()
			server.HaveBinlogAnnotate = server.HasBinlogRowAnnotate()
			server.HaveBinlogSync = server.HasBinlogDurable()
			server.HaveBinlogCompress = server.HasBinlogCompress()
			server.HaveBinlogSlaveUpdates = server.HasBinlogSlaveUpdates()
			server.HaveBinlogSlowqueries = server.HasBinlogSlowSlaveQueries()
			server.HaveGtidStrictMode = server.HasGtidStrictMode()
			server.HaveInnodbTrxCommit = server.HasInnoDBRedoLogDurable()
			server.HaveChecksum = server.HasInnoDBChecksum()
			server.HaveWsrep = server.HasWsrep()

			server.ReplicationTags = ""
			server.AddReplicationTag(server.HaveReadOnly, "READ_ONLY")
			server.AddReplicationTag(server.HaveEventScheduler, "SCHEDULER")
			server.AddReplicationTag(server.Strict == "ON" && server.IsMariaDB(), "GTID_STRICT_MODE")
			server.AddReplicationTag(server.HaveSlaveIdempotent, "IDEMPOTENT")
			server.AddReplicationTag(server.HaveSlaveOptimistic && server.IsMariaDB(), "OPTIMISTIC")
			server.AddReplicationTag(server.HaveSlaveSerialized && server.IsMariaDB(), "SERIALIZED")
			server.AddReplicationTag(server.HaveSlaveAggressive && server.IsMariaDB(), "AGFRESSIVE")
			server.AddReplicationTag(server.HaveSlaveMinimal && server.IsMariaDB(), "MINIMAL")
			server.AddReplicationTag(server.HaveSlaveConservative && server.IsMariaDB(), "CONSERVATIVE")
			server.AddReplicationTag(!server.HaveBinlog, "NO_BINLOG")
			server.AddReplicationTag(server.HaveBinlogRow, "ROW")
			server.AddReplicationTag(server.HaveBinlogMixed, "MIXED")
			server.AddReplicationTag(server.HaveBinlogStatement, "STATEMENT")
			server.AddReplicationTag(!server.HaveBinlogSync, "NO_SYNC")
			server.AddReplicationTag(!server.HaveBinlogRow, "NO_ANNOTATE")
			server.AddReplicationTag(server.HaveBinlogCompress && server.IsMariaDB(), "COMPRESS")
			server.AddReplicationTag(!server.HaveBinlogSlaveUpdates, "NO_SLAVE_UPDATES")
			server.AddReplicationTag(!server.HaveBinlogSlowqueries, "NO_IN_SLOW_QUERY_LOG")
			server.AddReplicationTag(!server.HaveGtidStrictMode && server.IsMariaDB(), "NO_STRICT_MODE")
			server.AddReplicationTag(server.HaveWsrep && server.IsMariaDB(), "WSREP")

			server.HaveSlowQueryLog = server.HasLogSlowQuery()
			server.HavePFS = server.HasLogPFS()
			if server.HavePFS && !server.HasAnyReseedingState() && (!cluster.IsInBackup() || server != cluster.GetBackupServer()) {
				server.HavePFSSlowQueryLog = server.HasLogPFSSlowQuery()
			}
			server.HaveMySQLGTID = server.HasMySQLGTID()
			server.RelayLogSize, _ = strconv.ParseUint(server.Variables.Get("RELAY_LOG_SPACE_LIMIT"), 10, 64)
			server.SlaveVariables = server.GetSlaveVariables()

			if server.DBVersion.IsMariaDB() {
				server.GTIDBinlogPos = gtid.NewList(server.Variables.Get("GTID_BINLOG_POS"))
				server.CurrentGtid = gtid.NewList(server.Variables.Get("GTID_CURRENT_POS"))
				server.SlaveGtid = gtid.NewList(server.Variables.Get("GTID_SLAVE_POS"))

				sid, err := strconv.ParseUint(server.Variables.Get("GTID_DOMAIN_ID"), 10, 64)
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Could not parse domain_id, reason: %s", err)
				} else {
					server.DomainID = uint64(sid)
				}
			} else {
				if !checkedGTID {
					// outside the MySQL/Percona 5.7+ path (MySQL before 5.7, an unknown flavor) the GTID fields and the UUID hash are
					// made here, after the case-kept read, as they always were; the 5.7+ snapshot was published with the variables read above
					server.GTIDBinlogPos = gtid.NewMySQLList(server.Variables.Get("GTID_EXECUTED"), server.GetCluster().GetCrcTable())
					server.GTIDExecuted = server.Variables.Get("GTID_EXECUTED")
					server.CurrentGtid = server.GTIDBinlogPos
				}
				server.SlaveGtid = gtid.NewList(server.Variables.Get("GTID_SLAVE_POS"))
				if !checkedGTID {
					server.HashUUID = crc64.Checksum([]byte(strings.ToUpper(server.Variables.Get("SERVER_UUID"))), server.GetCluster().GetCrcTable())
					//		fmt.Fprintf(os.Stdout, "gniac2 "+strings.ToUpper(server.Variables.Get("SERVER_UUID"))+" "+strconv.FormatUint(server.HashUUID, 10))
				}
			}
			// group replication is MySQL/Percona: its role was read in the MariaDB branch
			// only, so never on a server that can run it (#2170)
			if cluster.Conf.MultiMasterGrouprep {
				server.IsGroupReplicationMaster, err = dbhelper.IsGroupReplicationMaster(server.Conn, server.DBVersion, server.Host)
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Could not check group replication master: %s", err)
				}
				server.IsGroupReplicationSlave, err = dbhelper.IsGroupReplicationSlave(server.Conn, server.DBVersion, server.Host)
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Could not check group replication slave: %s", err)
				}
				if server.IsGroupReplicationSlave && server.State == stateUnconn {
					server.SetState(stateSlave)
				}
			}

			var sid uint64
			sid, err = strconv.ParseUint(server.Variables.Get("SERVER_ID"), 10, 64)
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Could not parse server_id, reason: %s", err)
			}
			server.ServerID = uint64(sid)

			server.EventStatus, logs, err = dbhelper.GetEventStatus(server.Conn, server.DBVersion)
			cluster.LogSQL(logs, err, server.URL, "Monitor", config.LvlDbg, "Could not get events status %s %s", server.URL, err)
			if err != nil {
				cluster.SetState("ERR00073", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00073"], server.URL), ErrFrom: "MON"})
			}
			if cluster.StateMachine.GetHeartbeats()%30 == 0 {
				server.SaveInfos()
				if !server.GetCluster().hasDesignatedMaster() && server.GetCluster().GetTopology() != config.TopoMultiMasterWsrep {
					server.CheckPrivileges()
				}

			} else {
				cluster.StateMachine.PreserveState("ERR00007", "ERR00006", "ERR00008", "ERR00015", "ERR00078", "ERR00009")
			}
			if cluster.Conf.FailEventScheduler && server.IsMaster() && !server.HasEventScheduler() {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Enable Event Scheduler on master")
				logs, err := server.SetEventScheduler(true)
				cluster.LogSQL(logs, err, server.URL, "MasterFailover", config.LvlErr, "Could not enable event scheduler on the  master")
			}

			if cluster.StateMachine.GetHeartbeats()%cpu_usage_dt == 0 && server.HasUserStats() {
				start_time = server.CpuFromStatWorkLoad(start_time)
			}
			server.CurrentWorkLoad()
			server.AvgWorkLoad()
			server.MaxWorkLoad()

		} // end not postgress

		// get Users
		users, logs, err := dbhelper.GetUsers(server.Conn, server.DBVersion)
		server.Users = dbhelper.FromNormalGrantsMap(server.Users, users)
		cluster.LogSQL(logs, err, server.URL, "Monitor", config.LvlDbg, "Could not get database users %s %s", server.URL, err)

		if cluster.Conf.MonitorScheduler {
			server.JobsCheckStates()
			server.JobsCheckRunning()
		} else if cluster.Conf.SchedulerJobsMode == "sql" {
			// SQL mode's job lifecycle is driven entirely by dbjobs_new.sh writing
			// to the jobs table -- that's its only interface with repman, it has
			// no other channel to report through. So even with the scheduler off,
			// this reads that table directly (JobsCheckRunning) rather than
			// falling back to jobsCheckRunningFromMemory()'s in-memory Done-only
			// heuristic, which has no notion of SQL state and left WARN0074 stuck
			// open for a task's entire lifetime instead of resolving when dbjobs
			// actually picks it up -- see JobsReconcileSQL's doc comment.
			if err := server.JobsReconcileSQL(); err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlDbg, "Job reconciliation skipped on %s: %s", server.URL, err)
			}
		} else {
			server.jobsCheckRunningFromMemory()
		}

		if cluster.Conf.MonitorProcessList {

			server.FullProcessList, logs, err = dbhelper.GetProcesslistTable(server.Conn, server.DBVersion, server.GetCluster().Conf.MonitorProcessListInactive, server.GetCluster().Conf.MonitorProcessListTransactions, server.GetCluster().Conf.MonitorProcessListInformationSchema, server.GetCluster().Conf.MonitorProcessListLimit, "", server.GetCluster().Conf.MonitorProcessListQueryLength)
			cluster.LogSQL(logs, err, server.URL, "Monitor", config.LvlDbg, "Could not get process %s %s", server.URL, err)
			if err != nil {
				cluster.SetState("ERR00075", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["ERR00075"], err), ServerUrl: server.URL, ErrFrom: "MON"})
			}
		}
	}
	if server.InCaptureMode {
		cluster.SetState("WARN0085", state.State{ErrType: config.LvlInfo, ErrDesc: fmt.Sprintf(clusterError["WARN0085"], server.URL), ServerUrl: server.URL, ErrFrom: "MON"})
	}

	logs := ""
	server.MasterStatus, logs, err = dbhelper.GetMasterStatus(server.Conn, server.DBVersion)
	cluster.LogSQL(logs, err, server.URL, "Monitor", config.LvlDbg, "Could not get master status %s %s", server.URL, err)
	if err != nil {
		// binary log might be closed for that server
	} else {
		server.BinaryLogFile = server.MasterStatus.File
		server.BinaryLogPos = strconv.FormatUint(uint64(server.MasterStatus.Position), 10)

		//Detach binlog process from main process
		go server.CheckBinaryLogs(false)
	}

	if !server.DBVersion.IsPostgreSQL() {
		server.BinlogDumpThreads, logs, err = dbhelper.GetBinlogDumpThreads(server.Conn, server.DBVersion)
		if err != nil {
			if strings.Contains(err.Error(), "Errcode: 28 ") || strings.Contains(err.Error(), "errno: 28 ") {
				// No space left on device
				server.IsFull = true
				cluster.SetState("WARN0100", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["WARN0100"], server.URL, err), ServerUrl: server.URL, ErrFrom: "CONF"})
				return nil
			}
		}
		server.IsFull = false
		cluster.LogSQL(logs, err, server.URL, "Monitor", config.LvlDbg, "Could not get binlogDumpthreads status %s %s", server.URL, err)
		if err != nil {
			cluster.SetState("ERR00014", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00014"], server.URL, err), ServerUrl: server.URL, ErrFrom: "CONF"})
		}

		if cluster.Conf.MonitorInnoDBStatus {
			// SHOW ENGINE INNODB STATUS
			engine, logs, err := dbhelper.GetEngineInnoDBVariables(server.Conn)
			server.EngineInnoDB = config.FromNormalStringMap(server.EngineInnoDB, engine)
			cluster.LogSQL(logs, err, server.URL, "Monitor", config.LvlDbg, "Could not get engine innodb status %s %s", server.URL, err)
		}
		// Gate on the LIVE flag (SwitchMonitorPFS disables it next tick — nothing is even spawned)
		// AND throttle to every N monitoring ticks: the digest capture is cumulative/slow-moving, so
		// re-running it every tick just hammers the client. Same modulo-tick idiom and 0=disabled
		// semantics as BackupReconcileInterval (cluster.go) / ResticFetchRepo.
		if cluster.Conf.MonitorPFS && cluster.Conf.MonitorPFSQueriesInterval > 0 &&
			cluster.StateMachine.GetHeartbeats()%int64(cluster.Conf.MonitorPFSQueriesInterval) == 0 {
			go server.GetPFSQueries()
		}

		if server.HaveDiskMonitor {
			server.Disks, logs, err = dbhelper.GetDisks(server.Conn, server.DBVersion)
			cluster.LogSQL(logs, err, server.URL, "Monitor", config.LvlDbg, "Could not get disks %s %s", server.URL, err)
		}
		if cluster.Conf.MonitorScheduler {
			server.CheckDisks()
		}

	} // End not PG

	if server.DBVersion.IsPostgreSQL() {
		// the WAL senders and the unused replication slots of this server, its binlog dump
		// threads as on MariaDB/MySQL: shown, and a hint only for the topology discovery, which
		// arms a primary from its standbys' and subscribers' own status (#2508)
		server.BinlogDumpThreads, logs, err = dbhelper.GetBinlogDumpThreads(server.Conn, server.DBVersion)
		cluster.LogSQL(logs, err, server.URL, "Monitor", config.LvlDbg, "Could not get WAL senders %s %s", server.URL, err)
		// a logical subscriber that received a replicated DDL may have a new table to subscribe
		server.postgresRefreshSubscriptionOnDDL()
		// the WAL archive (backup-binlogs) must not pile segments up in pg_wal
		server.postgresCheckWalArchiver()
	}

	// a container cap armed by a start or a provision is applied once the server is up
	server.ApplyOpenSVCPGCapIfPending()

	// Set channel source name is dangerous with multi cluster

	// SHOW SLAVE STATUS

	var native ReplicationList
	native, logs, err = server.refreshNativeLinks()
	cluster.LogSQL(logs, err, server.URL, "Monitor", config.LvlDbg, "Could not get slaves status %s %s", server.URL, err)
	// one list: the native channels, then the CDC feeds that write into this server
	// (replication_cdc.go), stored at once
	server.Replications = append(native, cluster.cdcFeedsOf(server)...)

	// select a replication status get an err if repliciations array is empty
	server.SlaveStatus, err = server.GetSlaveStatus(server.ReplicationSourceName)
	server.refreshReplicationLastReceived()
	if err != nil {
		// Do not reset  server.MasterServerID = 0 as we may need it for recovery
		if server.IsGroupReplicationSlave {
			server.IsSlave = server.IsGroupReplicationSlave
		} else {
			server.IsSlave = false
		}
		// no channel of replication-source-name: a child cluster's master replicates from its
		// parent through the parent's name, not its own. Its GTID mode is its links' (a GTID
		// channel to the parent, or a CDC feed, which always replicates by GTID), never left at
		// its zero value: the GUI and the positions read it (dev4-dwh 30/11: binlog file:pos
		// shown for a GTID link; an index-mode child, which has CDC feeds and no native channel,
		// was shown positional)
		server.HaveMariaDBGTID = server.DBVersion.IsMariaDB() && linksUseGTID(server.Replications)
	} else {

		server.IsSlave = true
		if server.DBVersion.IsPostgreSQL() {
			//PostgresQL as no server_id concept mimic via internal server id for topology detection
			var sid uint64
			sid, err = strconv.ParseUint(strconv.FormatUint(crc64.Checksum([]byte(server.SlaveStatus.MasterHost.String+server.SlaveStatus.MasterPort.String), cluster.GetCrcTable()), 10), 10, 64)
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "PG Could not assign server_id: %v", err)
			}
			// the primary is one of the monitored servers: use ITS internal id, which is
			// built from its monitored address (name + domain + port) and is what the
			// master lookup by server id compares with
			if src := cluster.GetServerFromURL(server.SlaveStatus.MasterHost.String + ":" + server.SlaveStatus.MasterPort.String); src != nil {
				sid = src.ServerID
			}
			server.SlaveStatus.MasterServerID = sid
			for _, r := range server.NativeReplications() {
				if row := mutableRow(r); row != nil {
					row.MasterServerID = sid
				}
			}

			server.SlaveGtid = gtid.NewList(server.SlaveStatus.GtidSlavePos.String)

		} else {
			if server.SlaveStatus.UsingGtid.String == "Slave_Pos" || server.SlaveStatus.UsingGtid.String == "Current_Pos" {
				server.HaveMariaDBGTID = true
			} else {
				server.HaveMariaDBGTID = false
			}
			if server.DBVersion.IsMySQLOrPerconaGreater57() && server.HasGTIDReplication() {
				// MySQL and Percona: the executed set through the MySQL GTID abstraction, which maps a UUID set onto the
				// same model as a MariaDB GTID (the MariaDB parser read a number out of the source UUID, #2451)
				server.SlaveGtid = gtid.NewMySQLList(server.SlaveStatus.ExecutedGtidSet.String, cluster.GetCrcTable())
			}
			server.AddReplicationTag(server.SlaveStatus.ReplicateDoTable.String != "" ||
				server.SlaveStatus.ReplicateDoDB.String != "" ||
				server.SlaveStatus.ReplicateIgnoreDB.String != "" ||
				server.SlaveStatus.ReplicateIgnoreTable.String != "" ||
				server.SlaveStatus.ReplicateWildIgnoreTable.String != "" ||
				server.SlaveStatus.ReplicateWildDoTable.String != "",
				"NO_ALL_SCHEMA")
		}
	}

	// if MaxScale exit at fetch variables and status part as not supported
	if cluster.Conf.MxsBinlogOn && server.IsMaxscale {
		return nil
	}
	server.PrevStatus = config.FromStringSyncMap(server.PrevStatus, server.Status)
	status, logs, err := dbhelper.GetStatus(server.Conn, server.DBVersion, server.HasLogMutex(), server.HasLogLatch(), server.HasLogPFSMemory())
	if err != nil {
		cluster.LogSQL(logs, err, server.URL, "Monitor", config.LvlDbg, "Could not get status  %s %s", server.URL, err)
	}
	server.Status = config.FromNormalStringMap(server.Status, status)
	server.HaveSemiSync = server.HasSemiSync()
	server.AddReplicationTag(server.HaveGtidStrictMode, "SEMISYNC")
	server.SemiSyncMasterStatus = server.IsSemiSyncMaster()
	server.SemiSyncSlaveStatus = server.IsSemiSyncReplica()
	server.IsWsrepSync = server.HasWsrepSync()
	server.AddReplicationTag(server.IsWsrepSync && server.IsMariaDB(), "WSREPSYNC")
	server.IsWsrepDonor = server.HasWsrepDonor()
	server.AddReplicationTag(server.IsWsrepDonor && server.IsMariaDB(), "DONOR")
	server.IsWsrepPrimary = server.HasWsrepPrimary()
	server.AddReplicationTag(server.IsWsrepPrimary && server.IsMariaDB(), "PRIMARY")
	if server.HasLogMutex() || server.HasLogLatch() {
		pfsinstruments, logs, err := dbhelper.GetPFSVariablesInstruments(server.Conn)
		server.PFSInstruments = config.FromNormalStringMap(server.PFSInstruments, pfsinstruments)
		if err != nil {
			cluster.LogSQL(logs, err, server.URL, "Monitor", config.LvlDbg, "Could not get PFS insruments %s %s", server.URL, err)
		}
	}
	server.ReplicationHealth = server.CheckReplication()
	server.checkLinkChanges()        // WARN0252, WARN0352: links repman stopped, reset or repointed and that do not run (T27, #2093)
	server.checkLinkActionErrs()     // WARN0373: an operator's stop or start that failed
	server.checkFilters()            // WARN0374: filters that differ from the master's refuse it as a candidate
	server.checkLogicalRestoreGate() // WARN0254: a restore with the binlog on paused for its replicas (#2124)
	server.checkChecksumWait()       // WARN0086: a table checksum waiting for this replica (#2465)
	server.checkRestoreKeptTables()  // WARN0280: tables the last restore kept as the server has them

	if server.IsSlave {
		if cluster.Conf.DelayStatCapture {
			if server.State == stateFailed || server.State == stateSlaveErr {
				server.DelayStat.UpdateSlaveErrorStat(cluster.Conf.DelayStatRotate)
			}
		}
	}

	//Since there is no len within sync.Map we use exists instead
	if pqps, ok := server.PrevStatus.CheckAndGet("QUERIES"); ok {
		qps, _ := strconv.ParseInt(server.Status.Get("QUERIES"), 10, 64)
		prevqps, _ := strconv.ParseInt(pqps, 10, 64)
		if server.MonitorTime-server.PrevMonitorTime > 0 {
			server.QPS = (qps - prevqps) / (server.MonitorTime - server.PrevMonitorTime)
		}
	}
	server.refreshReplicationParallelism()

	if server.HasHighNumberSlowQueries() {
		cluster.SetState("WARN0088", state.State{ErrType: config.LvlInfo, ErrDesc: fmt.Sprintf(clusterError["WARN0088"], server.URL), ServerUrl: server.URL, ErrFrom: "MON"})
	}
	server.setColumnstoreDownState()
	// monitor plugins
	if !server.DBVersion.IsPostgreSQL() {
		if cluster.StateMachine.GetHeartbeats()%60 == 0 {
			if cluster.Conf.MonitorPlugins {
				plugins, _, _ := dbhelper.GetPlugins(server.Conn, server.DBVersion)
				server.Plugins = dbhelper.FromNormalPluginsMap(server.Plugins, plugins)
				server.HaveMetaDataLocksLog = server.HasInstallPlugin("METADATA_LOCK_INFO")
				server.HaveQueryResponseTimeLog = server.HasInstallPlugin("QUERY_RESPONSE_TIME")
				server.HaveDiskMonitor = server.HasInstallPlugin("DISK")
				server.checkEnginesBundle()
				server.checkColumnstoreEngine()
				server.HaveSQLErrorLog = server.HasInstallPlugin("SQL_ERROR_LOG")
			}
			server.BinlogDumpThreads, logs, err = dbhelper.GetBinlogDumpThreads(server.Conn, server.DBVersion)
			if err != nil {
				if strings.Contains(err.Error(), "Errcode: 28 ") || strings.Contains(err.Error(), "errno: 28 ") {
					// No space left on device
					server.IsFull = true
					cluster.SetState("WARN0100", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["WARN0100"], server.URL, err), ServerUrl: server.URL, ErrFrom: "CONF"})
					return nil
				} else {
					cluster.LogSQL(logs, err, server.URL, "Monitor", config.LvlDbg, "Could not get plugins  %s %s", server.URL, err)
				}
			}
			server.IsFull = false
		}
		if server.DBVersion.Suffix != "ShardProxy" && server.HaveMetaDataLocksLog {
			server.MetaDataLocks, _, err = dbhelper.GetMetaDataLock(server.Conn, server.DBVersion)
			if err != nil {
				cluster.SetState("WARN0122", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["WARN0122"], fmt.Sprintf("Could not get Metat data locks  %s %s", server.URL, err.Error())), ErrFrom: "SRV", ServerUrl: server.URL})
			}
		}
	}
	server.CheckMaxConnections()

	// Initialize graphite monitoring
	if cluster.CanSendGraphiteMetrics() {
		go server.FetchDatabaseStats()
	}
	return nil
}

// freeze rejects the writes of the master a switchover demotes and shoots its transactions. It returns
// the session holding the server's global read lock, nil when the lock could not be taken: the caller
// releases it (lockSession.release) when the old master is demoted, and on every other path out of the
// switchover. The lock is never taken nor released through the pool: UNLOCK TABLES ran on another session
// of it and the lock stayed on an idle one, the next switchover's FLUSH TABLES blocking the monitoring tick
// behind it (#2553).
func (server *ServerMonitor) freeze() *lockSession {
	cluster := server.ClusterGroup
	if cluster.Conf.FailEventScheduler {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Freezing writes from Event Scheduler on %s", server.URL)
		logs, err := server.SetEventScheduler(false)
		cluster.LogSQL(logs, err, server.URL, "Freeze", config.LvlInfo, "Could not disable event scheduler on %s", server.URL)
	}
	if cluster.Conf.FailEventStatus {
		for _, v := range server.EventStatus {
			if v.Status == 3 {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Set DISABLE ON SLAVE for event %s %s on old master", v.Db, v.Name)
				logs, err := dbhelper.SetEventStatus(server.Conn, v, 3, server.DBVersion)
				cluster.LogSQL(logs, err, server.URL, "MasterFailover", config.LvlErr, "Could not Set DISABLE ON SLAVE for event %s %s on old master", v.Db, v.Name)
			}
		}
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Freezing writes stopping all slaves on %s", server.URL)
	logs, err := server.StopAllSlaves(LinkByFreeze)
	cluster.LogSQL(logs, err, server.URL, "Freeze", config.LvlInfo, "Could not stop replicas source on %s ", server.URL)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Freezing writes set read only on %s", server.URL)
	logs, err = server.SetReadOnly()
	cluster.LogSQL(logs, err, server.URL, "Freeze", config.LvlInfo, "Could not set %s as read-only: %s", server.URL, err)
	if err != nil {
		return nil
	}
	if cluster.Conf.SwitchLockUserOnFreeze {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Freezing writes locking users %s", server.URL)
		err = server.LockUsers()
		cluster.LogSQL(logs, err, server.URL, "Freeze", config.LvlInfo, "Could not lock all users %s : %s", server.URL, err)
	}
	for i := cluster.Conf.SwitchWaitKill; i > 0; i -= 500 {
		threads, logs, err := dbhelper.CheckLongRunningWrites(server.Conn, 0)
		cluster.LogSQL(logs, err, server.URL, "Freeze", config.LvlInfo, "Could not check long running writes %s as read-only: %s", server.URL, err)
		if threads == 0 {
			break
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Freezing writes Waiting for %d write threads to complete %s", threads, server.URL)
		time.Sleep(500 * time.Millisecond)
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Freezing writes saving max_connections on %s ", server.URL)

	server.maxConn, logs, err = dbhelper.GetVariableByName(server.Conn, "MAX_CONNECTIONS", server.DBVersion)
	cluster.LogSQL(logs, err, server.URL, "Freeze", config.LvlInfo, "Could not save max_connections value on %s", server.URL)
	if err != nil {

	} else {
		if cluster.Conf.SwitchDecreaseMaxConn {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Freezing writes decreasing max_connections to 1 on %s ", server.URL)
			logs, err := dbhelper.SetMaxConnections(server.Conn, strconv.FormatInt(cluster.Conf.SwitchDecreaseMaxConnValue, 10), server.DBVersion)
			cluster.LogSQL(logs, err, server.URL, "Freeze", config.LvlInfo, "Could not set max_connections to 1 on %s %s", server.URL, err)
		}
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Freezing writes killing all other remaining threads on  %s", server.URL)
	dbhelper.KillThreads(server.Conn, server.DBVersion)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Freezing writes rejecting writes via FTWRL on %s ", server.URL)
	timeout := cluster.switchoverLockTimeout()
	lock, logs, err := server.takeReadLock(timeout)
	cluster.LogSQL(logs, err, server.URL, "MasterFailover", config.LvlWarn, "Could not lock tables on %s : %s", server.URL, err)
	if lockWaitExpired(err) {
		cluster.setSwitchoverLockWaitState(server, "its read lock (FLUSH TABLES WITH READ LOCK)", err, "the switchover went on without it: read_only stops the writes of the application, not those of a SUPER session")
	}

	// https://github.com/signal18/replication-manager/issues/378
	// On the session that holds the read lock, as a consistent dump does: another session's rotation
	// could wait behind the lock.
	var rotateOn sqlx.ExecerContext = server.Conn
	if lock != nil {
		rotateOn = lock.conn
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout+lockSessionMargin)
	logs, err = dbhelper.FlushBinaryLogs(ctx, rotateOn, server.DBVersion)
	cancel()
	cluster.LogSQL(logs, err, server.URL, "MasterFailover", config.LvlInfo, "Could not flush binary logs on %s", server.URL)

	if cluster.Conf.FailoverSemiSyncState {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Set semisync replica and disable semisync leader %s", server.URL)
		logs, err := server.SetSemiSyncReplica()
		cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlInfo, "Failed Set semisync replica and disable semisync  %s, %s", server.URL, err)
	}

	return lock
}

// relayLogStatus is the status row of the managed channel (replication-source-name) that
// ReadAllRelayLogs waits on. The first read named the default channel "" (since 2019): with a
// named channel it found no row, its empty Using_Gtid ended the wait at once, and the failover
// reset a candidate that had not applied its relay log (a test failover: IO at 1309861, applied
// 1308314, 1547 received transactions dropped, the old master then rejoined as not diverged).
func (server *ServerMonitor) relayLogStatus() (dbhelper.SlaveStatus, string, error) {
	return dbhelper.GetMSlaveStatus(server.Conn, server.ClusterGroup.Conf.MasterConn, server.DBVersion)
}

func (server *ServerMonitor) ReadAllRelayLogs() error {
	cluster := server.ClusterGroup
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Reading all relay logs on %s", server.URL)
	if server.DBVersion.IsMariaDB() && server.HaveMariaDBGTID {
		ss, logs, err := server.relayLogStatus()
		cluster.LogSQL(logs, err, server.URL, "ReadAllRelayLogs", config.LvlInfo, "Could not get slave status %s %s", server.URL, err)
		if err != nil {
			return err
		}
		server.Refresh()
		myGtid_IO_Pos := gtid.NewList(ss.GtidIOPos.String)
		myGtid_Slave_Pos := server.SlaveGtid
		//myGtid_Slave_Pos := gtid.NewList(ss.GtidSlavePos.String)
		//https://jira.mariadb.org/browse/MDEV-14182

		for !myGtid_Slave_Pos.Equal(myGtid_IO_Pos) && ss.UsingGtid.String != "" && ss.GtidSlavePos.String != "" && server.State != stateFailed {
			server.Refresh()
			ss, logs, err = server.relayLogStatus()
			cluster.LogSQL(logs, err, server.URL, "ReadAllRelayLogs", config.LvlInfo, "Could not get slave status %s %s", server.URL, err)

			if err != nil {
				return err
			}
			time.Sleep(500 * time.Millisecond)
			myGtid_IO_Pos = gtid.NewList(ss.GtidIOPos.String)
			myGtid_Slave_Pos = server.SlaveGtid

			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting sync IO_Pos:%s, Slave_Pos:%s", myGtid_IO_Pos.Sprint(), myGtid_Slave_Pos.Sprint())
		}
	} else {
		ss, logs, err := server.ReplicationLink().Status()
		cluster.LogSQL(logs, err, server.URL, "ReadAllRelayLogs", config.LvlInfo, "Could not get slave status %s %s", server.URL, err)
		if err != nil {
			return err
		}
		for true {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting sync IO_Pos:%s/%s, Slave_Pos:%s %s", ss.MasterLogFile.String, ss.ReadMasterLogPos.String, ss.RelayMasterLogFile.String, ss.ExecMasterLogPos.String)
			if ss.MasterLogFile == ss.RelayMasterLogFile && ss.ReadMasterLogPos == ss.ExecMasterLogPos {
				break
			}
			ss, logs, err = server.ReplicationLink().Status()
			cluster.LogSQL(logs, err, server.URL, "ReadAllRelayLogs", config.LvlErr, "Could not get slave status %s %s", server.URL, err)
			if err != nil {
				return err
			}
			if strings.Contains(ss.SlaveSQLRunningState.String, "Slave has read all relay log") {
				break
			}

			time.Sleep(500 * time.Millisecond)
		}
	}
	return nil
}

// setMySQLGTIDSnapshot publishes the GTID snapshot of a MySQL or Percona server: the executed set it holds, the lists made from it and
// the hash of its UUID (the identity the election adds for the primary's own transactions), all from the one variables read that
// acquired them. The latest snapshot replaces the previous one and nothing accumulates. A refresh whose read did not acquire the set
// does not call it: the previous snapshot stays, the zero value before a first one, which the election reads as no reference.
func (server *ServerMonitor) setMySQLGTIDSnapshot(executed, serverUUID string) {
	crc := server.GetCluster().GetCrcTable()
	server.GTIDBinlogPos = gtid.NewMySQLList(executed, crc)
	server.GTIDExecuted = executed
	server.CurrentGtid = server.GTIDBinlogPos
	server.HashUUID = crc64.Checksum([]byte(strings.ToUpper(serverUUID)), crc)
}

func (server *ServerMonitor) LogReplPostion() {
	cluster := server.ClusterGroup
	server.Refresh()
	if server.CurrentGtid == nil || server.SlaveGtid == nil || server.GTIDBinlogPos == nil {
		// no GTID lists on PostgreSQL (nil dereference killed the monitor in a rolling restart, 2026-10-06)
		return
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Server:%s Current GTID:%s Slave GTID:%s Binlog Pos:%s", server.URL, server.CurrentGtid.Sprint(), server.SlaveGtid.Sprint(), server.GTIDBinlogPos.Sprint())
}

func (server *ServerMonitor) Close() {
	server.CloseBinlogEventSyncer()
	server.Conn.Close()
}

func (server *ServerMonitor) writeState() error {
	server.LogReplPostion()
	f, err := os.Create("/tmp/repmgr.state")
	if err != nil {
		return err
	}
	if server.GTIDBinlogPos == nil {
		return errors.New("No GTID Binlog Position")
	}
	_, err = f.WriteString(server.GTIDBinlogPos.Sprint())
	if err != nil {
		return err
	}
	return nil
}

func (server *ServerMonitor) delete(sl *serverList) {
	lsm := *sl
	for k, s := range lsm {
		if server.URL == s.URL {
			lsm[k] = lsm[len(lsm)-1]
			lsm[len(lsm)-1] = nil
			lsm = lsm[:len(lsm)-1]
			break
		}
	}
	*sl = lsm
}

func (server *ServerMonitor) ResetMaster() (string, error) {
	if server.Conn == nil {
		return "", errors.New("No database connection pool")
	}
	cluster := server.ClusterGroup
	return dbhelper.ResetMaster(server.Conn, cluster.Conf.MasterConn, server.DBVersion)
}

func (server *ServerMonitor) ResetPFSQueries() error {
	return server.ExecQueryNoBinLog("truncate performance_schema.events_statements_summary_by_digest", 5*time.Second)
}

func (server *ServerMonitor) FlushLogs() (string, error) {
	if server.Conn == nil {
		return "", errors.New("No database connection pool")
	}
	return dbhelper.FlushBinaryLogsLocal(server.Conn)
}

// FlushTables runs FLUSH TABLES on a session of its own, within db-servers-exec-timeout (the session's
// lock_wait_timeout, and a client deadline a little longer): it waits for the tables in use and for a
// global read lock held by another session, never longer (#2553).
func (server *ServerMonitor) FlushTables() (string, error) {
	return server.execOnLockSession(server.ClusterGroup.dbExecTimeout(), dbhelper.FlushTables)
}

func (server *ServerMonitor) Uprovision() {
	cluster := server.ClusterGroup
	// Serialise errorChan use against other provision/unprovision ops (#1769).
	cluster.provisioningMutex.Lock()
	defer cluster.provisioningMutex.Unlock()
	go cluster.OpenSVCUnprovisionDatabaseService(server)
	if err := <-cluster.errorChan; err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not unprovision database service %s: %s", server.ServiceName, err)
	}
}

func (server *ServerMonitor) Provision() {
	cluster := server.ClusterGroup
	cluster.OpenSVCProvisionDatabaseService(server)
}

func (server *ServerMonitor) KillThread(id string) (string, error) {
	return dbhelper.KillThread(server.Conn, id, server.DBVersion)
}

func (server *ServerMonitor) KillQuery(id string) (string, error) {
	return dbhelper.KillQuery(server.Conn, id, server.DBVersion)
}

func (server *ServerMonitor) ExecQueryNoBinLog(query string, timeout time.Duration) (err error) {
	cluster := server.ClusterGroup
	DbConn := server.Conn
	if DbConn == nil {
		return fmt.Errorf("No connection pool on %s: query:%s", query, err)
	}

	conn, err := server.GetConnNoBinlog(DbConn)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error connection in exec query no log %s %s", query, err)
		return err
	}
	defer conn.Close()

	_, err = server.ConnExecQueryWithTimeout(conn.Conn, timeout, query)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error query %s %s", query, err)
		return err
	}

	return err
}

func (server *ServerMonitor) ExecScriptSQL(queries []string) (error, bool) {
	cluster := server.ClusterGroup
	hasreadonlyvar := false
	if server.State == stateFailed {
		errmsg := "Can't execute script on failed server: " + server.URL
		return errors.New(errmsg), hasreadonlyvar
	}
	for _, query := range queries {
		if strings.Trim(query, " ") == "" {
			continue
		}
		_, err := server.Conn.Exec(query)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Apply config: %s %s", query, err)
			if driverErr, ok := err.(*mysql.MySQLError); ok {
				// access denied
				if driverErr.Number == 1238 {
					hasreadonlyvar = true
				}
			}
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Apply dynamic config: %s", query)
	}
	return nil, hasreadonlyvar
}

func (server *ServerMonitor) InstallPlugin(name string) error {
	val, ok := server.Plugins.CheckAndGet(name)

	if !ok {
		return errors.New("Plugin not loaded")
	} else {
		if val.Status == "NOT INSTALLED" {
			query := "INSTALL PLUGIN " + name + " SONAME '" + val.Library.String + "'"
			err := server.ExecQueryNoBinLog(query, 5*time.Second)
			if err != nil {
				return err
			}
			val.Status = "ACTIVE"
			server.Plugins.Set(name, val)
		} else {
			return errors.New("Already Install Plugin")
		}
	}
	return nil
}

func (server *ServerMonitor) UnInstallPlugin(name string) error {
	val, ok := server.Plugins.CheckAndGet(name)
	if !ok {
		return errors.New("Plugin not loaded")
	} else {
		if val.Status == "ACTIVE" {
			query := "UNINSTALL PLUGIN " + name
			err := server.ExecQueryNoBinLog(query, 5*time.Second)
			if err != nil {
				return err
			}
			val.Status = "NOT INSTALLED"
			server.Plugins.Set(name, val)
		} else {
			return errors.New("Already not installed Plugin")
		}
	}
	return nil
}

func (server *ServerMonitor) LockUsers() error {
	query := ""
	cluster := server.ClusterGroup
	for _, u := range server.Users.ToNewMap() {
		if u.User != cluster.GetDbUser() && u.User != cluster.GetRplUser() && u.User != "root" {
			query = "ALTER USER '" + u.User + "'@'" + u.Host + "' ACCOUNT LOCK"
			err := server.ExecQueryNoBinLog(query, 5*time.Second)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (server *ServerMonitor) UnLockUsers() error {
	query := ""
	cluster := server.ClusterGroup
	for _, u := range server.Users.ToNewMap() {
		if u.User != cluster.GetDbUser() && u.User != cluster.GetRplUser() && u.User != "root" {
			query = "ALTER USER '" + u.User + "'@'" + u.Host + "' ACCOUNT UNLOCK"
			err := server.ExecQueryNoBinLog(query, 5*time.Second)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (server *ServerMonitor) Capture(cstate *state.CapturedState) error {
	cluster := server.ClusterGroup
	if server.InCaptureMode {
		return nil
	}
	//Log the server url
	cstate.ServerURLs = append(cstate.ServerURLs, server.URL)
	// cluster.GetStateMachine().CapturedState.Store(cstate.ErrKey, cstate)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Capture %s on server %s", cstate.ErrKey, server.URL)

	go server.CaptureLoop(cluster.GetStateMachine().GetHeartbeats())
	go server.JobCapturePurge(cluster.Conf.WorkingDir+"/"+cluster.Name, cluster.Conf.MonitorCaptureFileKeep)
	return nil
}

func (server *ServerMonitor) SaveInfos() error {
	type Save struct {
		Variables             map[string]string          `json:"variables"`
		ProcessList           []dbhelper.Processlist     `json:"processlist"`
		Status                map[string]string          `json:"status"`
		SlaveStatus           []dbhelper.SlaveStatus     `json:"slavestatus"`
		MaxSlowQueryTimestamp int64                      `json:"maxSlowQueryTimestamp"`
		DictTables            map[string]*dbhelper.Table `json:"dictTables,omitempty"`
		JobResults            map[string]*config.Task    `json:"jobResults,omitempty"`
	}
	var clsave Save
	clsave.Variables = server.SensitiveVariables.ToNewMap()
	clsave.Status = server.Status.ToNewMap()
	clsave.ProcessList = server.FullProcessList
	clsave.SlaveStatus = server.LastSeenReplications.OfKind(ReplicationKindNative).Rows()
	clsave.MaxSlowQueryTimestamp = server.MaxSlowQueryTimestamp
	// DictTables saved separately in dicttables.json (not pushed to git)
	if server.JobResults != nil {
		clsave.JobResults = server.JobResults.ToNewMap()
	}
	saveJSON, _ := json.MarshalIndent(clsave, "", "\t")
	err := os.WriteFile(server.Datadir+"/serverstate.json", saveJSON, 0644)
	if err != nil {
		return errors.New("SaveInfos" + err.Error())
	}
	server.SaveDictTables()
	server.SaveEventSchema()
	return nil
}

// SaveDictTables persists table metadata to a separate file so that
// size changes do not generate git diffs in serverstate.json.
func (server *ServerMonitor) SaveDictTables() {
	if server.DictTables == nil {
		return
	}
	tables := server.DictTables.ToNewMap()
	if len(tables) == 0 {
		return
	}
	data, err := json.MarshalIndent(tables, "", "\t")
	if err != nil {
		return
	}
	os.WriteFile(server.Datadir+"/dicttables.json", data, 0644)
}

// ReloadDictTables restores DictTables from dicttables.json (preferred) or
// from a legacy serverstate.json dictTables field. Also recomputes cluster
// WorkLoad totals so the dashboard has them immediately on restart.
func (server *ServerMonitor) ReloadDictTables(legacyTables map[string]*dbhelper.Table) {
	cluster := server.ClusterGroup
	tables := make(map[string]*dbhelper.Table)

	// Try separate file first
	if data, err := os.ReadFile(server.Datadir + "/dicttables.json"); err == nil {
		if err := json.Unmarshal(data, &tables); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr,
				"Error parsing dicttables.json for server %s: %v", server.URL, err)
			tables = make(map[string]*dbhelper.Table)
		}
	}

	// Fall back to legacy serverstate.json field
	if len(tables) == 0 && len(legacyTables) > 0 {
		tables = legacyTables
	}

	if len(tables) == 0 {
		return
	}

	if server.DictTables == nil {
		server.DictTables = dbhelper.NewTablesMap()
	}
	var tottablesize, totindexsize int64
	for k, v := range tables {
		// no checksum survives a restart: one saved running (PR) or waiting (WA) never
		// ends, and kept ChecksumIsRunning true for good (#2465)
		if v != nil && (v.TableSync == "PR" || v.TableSync == "WA") {
			v.TableSync = ""
		}
		server.DictTables.Set(k, v)
		tottablesize += v.DataLength
		totindexsize += v.IndexLength
	}
	// Make totals available immediately so the dashboard does not show
	// "cluster totals missing" before topology discovery.
	if tottablesize > 0 || totindexsize > 0 {
		cluster.WorkLoad.DBTableSize = tottablesize
		cluster.WorkLoad.DBIndexSize = totindexsize
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"Restored %d table definitions from cache for server %s", len(tables), server.URL)
}

func (server *ServerMonitor) ReloadSaveInfosVariables() error {
	cluster := server.ClusterGroup
	type Save struct {
		Variables             map[string]string          `json:"variables"`
		ProcessList           []dbhelper.Processlist     `json:"processlist"`
		Status                map[string]string          `json:"status"`
		SlaveStatus           []dbhelper.SlaveStatus     `json:"slavestatus"`
		MaxSlowQueryTimestamp int64                      `json:"maxSlowQueryTimestamp"`
		DictTables            map[string]*dbhelper.Table `json:"dictTables,omitempty"`
		JobResults            map[string]*config.Task    `json:"jobResults,omitempty"`
	}

	var clsave Save
	file, err := os.ReadFile(server.Datadir + "/serverstate.json")
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "No file found %s: %v\n", server.Datadir+"/serverstate.json", err)
		return err
	}
	err = json.Unmarshal(file, &clsave)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "File error: %v\n", err)
		return err
	}
	if server.SensitiveVariables == nil {
		server.SensitiveVariables = new(config.StringsMap)
	}
	server.SensitiveVariables = config.FromNormalStringMap(server.SensitiveVariables, clsave.Variables)
	server.VariablesMap.SetRuntimeValues(clsave.Variables)
	server.MaxSlowQueryTimestamp = clsave.MaxSlowQueryTimestamp
	// Restore table dictionary from dicttables.json (preferred) or legacy
	// serverstate.json dictTables field. Provides schema metadata immediately
	// on restart before the first MonitorSchema cycle runs, and preserves
	// checksum state (TableSync, TableChunksError) across restarts.
	server.ReloadDictTables(clsave.DictTables)
	// Restore the scheduled database events of the last schema scan
	// (eventschema.json), as the table dictionary.
	server.ReloadEventSchema()
	// Restore job results — preserves last task states across restarts so
	// the maintenance tab shows history and in-progress detection works.
	if len(clsave.JobResults) > 0 {
		if server.JobResults == nil {
			server.JobResults = config.NewTasksMap()
		}
		for k, v := range clsave.JobResults {
			server.JobResults.Set(k, v)
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
			"Restored %d job results from cache for server %s", len(clsave.JobResults), server.URL)
	}
	return nil
}

// serverCapture is one capture file (capture_<server>_<time>.json) of CaptureLoop.
type serverCapture struct {
	ProcessList  []dbhelper.Processlist `json:"processlist"`
	InnoDBStatus string                 `json:"innodbstatus"`
	Status       map[string]string      `json:"status"`
	SlaveSatus   []dbhelper.SlaveStatus `json:"slavestatus"`
}

// maskSecrets masks the password literals of every server text a capture file keeps, before it is
// written (law F10): a replication error quotes the statement it failed on (CREATE USER ...
// IDENTIFIED BY '<password>'), the processlist and the InnoDB status show the running statements.
// The readers mask the replication status and the processlist already; this is the last check
// before the disk, and it is the only one for the InnoDB status.
func (c *serverCapture) maskSecrets() {
	c.InnoDBStatus = sqlmask.Secrets(c.InnoDBStatus)
	dbhelper.MaskProcesslist(c.ProcessList)
	for i := range c.SlaveSatus {
		c.SlaveSatus[i].MaskSecrets()
	}
}

func (server *ServerMonitor) CaptureLoop(start int64) {
	cluster := server.ClusterGroup

	server.SetInCaptureMode(true)
	defer server.SetInCaptureMode(false)

	t := time.Now()
	logs := ""
	var err error
	var curHB int64 = start
	for {

		var clsave serverCapture
		clsave.ProcessList, logs, err = dbhelper.GetProcesslistTable(server.Conn, server.DBVersion, server.GetCluster().Conf.MonitorProcessListInactive, server.GetCluster().Conf.MonitorProcessListTransactions, false, server.GetCluster().Conf.MonitorProcessListLimit, "", server.GetCluster().Conf.MonitorProcessListQueryLength)
		cluster.LogSQL(logs, err, server.URL, "CaptureLoop", config.LvlDbg, "Failed Processlist for server %s: %s ", server.URL, err)

		clsave.InnoDBStatus, logs, err = dbhelper.GetEngineInnoDBStatus(server.Conn)
		cluster.LogSQL(logs, err, server.URL, "CaptureLoop", config.LvlDbg, "Failed InnoDB Status for server %s: %s ", server.URL, err)
		clsave.Status, logs, err = dbhelper.GetStatus(server.Conn, server.DBVersion, server.HasLogMutex(), server.HasLogLatch(), server.HasLogPFSMemory())
		cluster.LogSQL(logs, err, server.URL, "CaptureLoop", config.LvlDbg, "Failed Status for server %s: %s ", server.URL, err)

		clsave.SlaveSatus, logs, err = server.readNativeLinks((!cluster.Conf.MxsBinlogOn || !server.IsMaxscale) && server.DBVersion.IsMariaDB())
		cluster.LogSQL(logs, err, server.URL, "CaptureLoop", config.LvlDbg, "Failed Slave Status for server %s: %s ", server.URL, err)

		clsave.maskSecrets()
		saveJSON, _ := json.MarshalIndent(clsave, "", "\t")
		err = os.WriteFile(cluster.Conf.WorkingDir+"/"+cluster.Name+"/capture_"+server.Name+"_"+t.Format("20060102150405")+".json", saveJSON, 0644)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Exit loop %s with error %v\n", server.URL, err)
			return
		}

		for curHB == cluster.GetStateMachine().GetHeartbeats() {
			time.Sleep(10 * time.Millisecond)
		}

		curHB = cluster.GetStateMachine().GetHeartbeats()

		if curHB >= start+5 {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Exit loop %s. Start HB: %d, Stop HB: %d ", server.URL, start, curHB-1)
			break
		}
	}
}

func (server *ServerMonitor) RotateSystemLogs() {
	cluster := server.ClusterGroup
	if server.HasLogsInSystemTables() && !server.IsDown() {
		if server.HasLogSlowQuery() {
			err := server.RotateLogs("slow_log")
			if err != nil && !isNoConnPoolError(err) {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Rotate slow log: %v", err)
			}
		}
		if server.HasLogGeneral() {
			err := server.RotateLogs("general_log")
			if err != nil && !isNoConnPoolError(err) {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Rotate general log: %v", err)
			}
		}
	}
}

func (server *ServerMonitor) RotateLogs(logtype string) error {
	cluster := server.ClusterGroup
	num, err := server.RotateTableToTime("replication_manager_schema", logtype)
	if err != nil {
		return err
	}
	if num > 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Log rotate on %s, %d tables rotated", server.URL, num)
	}
	return nil
}

func (server *ServerMonitor) RotateTableToTime(database string, table string) (int, error) {
	cluster := server.ClusterGroup
	dropped := 0

	if server.Conn == nil {
		return 0, fmt.Errorf("No connection pool on %s", server.URL)
	}

	Conn, err := server.GetConnNoBinlog(server.Conn)
	if err != nil {
		return 0, err
	}
	defer Conn.Close()

	_, err = server.ConnExecQueryWithTimeout(Conn.Conn, JobTimeout, "USE "+database)
	if err != nil {
		return 0, err
	}

	if !server.IsPostgreSQLHost() {
		_, err = server.ConnExecQueryWithTimeout(Conn.Conn, JobTimeout, "set sql_log_bin=0")
		if err != nil {
			return 0, err
		}
	}

	cleantables := []string{}

	query := "SHOW TABLES LIKE '" + table + "_%'"
	err = server.ConnSelectQueryWithTimeout(Conn.Conn, 5*time.Second, &cleantables, query)
	if err != nil {
		return dropped, err
	}

	numtbl := len(cleantables)
	keep := cluster.Conf.SchedulerMaintenanceDatabaseLogsTableKeep

	if numtbl > keep {
		// remove latest tables from remove slice
		cleantables = cleantables[:numtbl-keep]

		// Start dropping
		for _, row := range cleantables {
			if _, err := server.ConnExecQueryWithTimeout(Conn.Conn, 5*time.Second, "DROP TABLE "+database+"."+row); err != nil {
				return dropped, err
			} else {
				dropped++
			}
		}
	}

	return dropped, nil
}

func (server *ServerMonitor) WaitInnoDBPurge() error {
	query := "SET GLOBAL innodb_purge_rseg_truncate_frequency=1"
	server.ExecQueryNoBinLog(query, 5*time.Second)
	ct := 0
	for {
		if server.EngineInnoDB.Get("history_list_lenght_inside_innodb") == "0" {
			return nil
		}
		if ct == 1200 {
			return errors.New("Waiting to long for history_list_lenght_inside_innodb 0")
		}
	}
}

func (server *ServerMonitor) Shutdown() error {
	if server.Conn == nil {
		return errors.New("No database connection pool")
	}
	cluster := server.ClusterGroup
	cmd := "SHUTDOWN"
	if server.DBVersion.IsMariaDB() && server.DBVersion.Major >= 10 && server.DBVersion.Minor >= 4 && server.IsMaster() {
		cmd = "SHUTDOWN WAIT FOR ALL SLAVES"
	}
	_, err := server.Conn.Exec(cmd)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "TEST", "Shutdown failed %s", err)
		return err
	}
	return nil
}

// ShutdownClean performs a clean shutdown suitable for version upgrades.
// Sets innodb_fast_shutdown=0 so InnoDB performs a full purge and change buffer
// merge before stopping — required for safe major version upgrades where redo log
// format may change. Masters also use SHUTDOWN WAIT FOR ALL SLAVES.
func (server *ServerMonitor) ShutdownClean() error {
	if server.Conn == nil {
		return errors.New("No database connection pool")
	}
	cluster := server.ClusterGroup

	// Force full InnoDB purge before shutdown — required for version upgrades
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"Setting innodb_fast_shutdown=0 on %s for clean upgrade shutdown", server.URL)
	_, err := server.Conn.Exec("SET GLOBAL innodb_fast_shutdown = 0")
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
			"Failed to set innodb_fast_shutdown=0 on %s: %s (proceeding with shutdown)", server.URL, err)
		// Non-fatal: proceed with shutdown anyway
	}

	cmd := "SHUTDOWN"
	if server.DBVersion.IsMariaDB() && server.DBVersion.Major >= 10 && server.DBVersion.Minor >= 4 && server.IsMaster() {
		cmd = "SHUTDOWN WAIT FOR ALL SLAVES"
	}
	_, err = server.Conn.Exec(cmd)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr,
			"Clean shutdown failed on %s: %s", server.URL, err)
		return err
	}
	return nil
}

func (server *ServerMonitor) ChangeMasterTo(master *ServerMonitor, master_use_gitd string, reason string) error {
	logs := ""
	cluster := server.ClusterGroup
	var err error
	if server.State == stateFailed {
		return errors.New("Change master canceled cause by state failed")
	}

	hasMyGTID := server.HasMySQLGTID()
	if cluster.Conf.MultiMasterGrouprep {
		//MySQL group replication
		opt := cluster.GetChangeMasterBaseOptForReplGroup(server)
		logs, err = server.ReplicationLink().ChangeSource(SourceOf(opt), opt, reason)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Group Replication bootstrapped for %v", server.URL)
	} else if !cluster.Conf.ForceSlaveNoGtid && server.DBVersion.IsMariaDB() && server.DBVersion.Major >= 10 {
		//mariadb using GTID
		master.Refresh()
		_, err = server.Conn.Exec("SET GLOBAL gtid_slave_pos = \"" + master.CurrentGtid.Sprint() + "\"")
		if err != nil {
			return err
		}
		changemasteropt := cluster.GetChangeMasterBaseOptForSlave(server, master, server.IsDelayed)
		changemasteropt.Mode = master_use_gitd
		logs, err = server.ReplicationLink().ChangeSource(SourceOf(changemasteropt), changemasteropt, reason)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Replication bootstrapped on %s with %s as master", server.URL, master.URL)
	} else if hasMyGTID && !cluster.Conf.ForceSlaveNoGtid {
		// MySQL GTID
		changemasteropt := cluster.GetChangeMasterBaseOptForSlave(server, master, server.IsDelayed)
		changemasteropt.Mode = "MASTER_AUTO_POSITION"
		logs, err = server.ReplicationLink().ChangeSource(SourceOf(changemasteropt), changemasteropt, reason)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Replication bootstrapped on %s with MySQL GTID replication style and %s as master", server.URL, master.URL)

	} else {
		changemasteropt := cluster.GetChangeMasterBaseOptForSlave(server, master, server.IsDelayed)
		changemasteropt.Mode = "POSITIONAL"
		changemasteropt.Logfile = master.BinaryLogFile
		changemasteropt.Logpos = master.BinaryLogPos
		logs, err = server.ReplicationLink().ChangeSource(SourceOf(changemasteropt), changemasteropt, reason)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Replication bootstrapped on %s with old replication style and %s as master", server.URL, master.URL)
	}
	if err != nil {
		cluster.LogSQL(logs, err, server.URL, "BootstrapReplication", config.LvlErr, "Replication can't be bootstrap for server %s with %s as master: %s ", server.URL, master.URL, err)
	}
	_, err = server.ReplicationLink().Start(reason)
	if err != nil {
		err = errors.New(fmt.Sprintln("Can't start slave: ", err))
	}
	return err
}

func (server *ServerMonitor) CertificatesReload() error {
	if server.Conn == nil {
		return errors.New("No database connection pool")
	}
	cluster := server.ClusterGroup
	cmd := "ALTER INSTANCE RELOAD TLS"
	if server.DBVersion.IsMariaDB() && server.DBVersion.Major >= 10 && server.DBVersion.Minor >= 4 {
		cmd = "FLUSH SSL"
	}
	_, err := server.Conn.Exec(cmd)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Reload certificatd %s", err)
		return err
	}
	return nil
}

func (server *ServerMonitor) CurrentWorkLoad() {
	new_current_WorkLoad := server.WorkLoad.GetOrNew("current")
	new_current_WorkLoad.Connections = server.GetServerConnections()
	new_current_WorkLoad.CpuThreadPool = server.GetCPUUsageFromThreadsPool()
	new_current_WorkLoad.QPS = server.QPS
	server.WorkLoad.Set("current", new_current_WorkLoad)

}

func (server *ServerMonitor) AvgWorkLoad() {
	new_avg_WorkLoad := server.WorkLoad.Get("average")
	if server.WorkLoad.Get("average").Connections > 0 {
		new_avg_WorkLoad.Connections = (server.GetServerConnections() + server.WorkLoad.Get("average").Connections) / 2
	} else {
		new_avg_WorkLoad.Connections = server.GetServerConnections()
	}

	if server.WorkLoad.Get("average").CpuThreadPool > 0 {
		new_avg_WorkLoad.CpuThreadPool = (server.GetCPUUsageFromThreadsPool() + server.WorkLoad.Get("average").CpuThreadPool) / 2
	} else {
		new_avg_WorkLoad.CpuThreadPool = server.GetCPUUsageFromThreadsPool()
	}

	if server.WorkLoad.Get("average").QPS > 0 {
		new_avg_WorkLoad.QPS = (server.QPS + server.WorkLoad.Get("average").QPS) / 2
	} else {
		new_avg_WorkLoad.QPS = server.WorkLoad.Get("average").QPS
	}

	server.WorkLoad.Set("average", new_avg_WorkLoad)
}

func (server *ServerMonitor) MaxWorkLoad() {
	max_workLoad := server.WorkLoad.Get("max")
	if server.GetServerConnections() > server.WorkLoad.Get("max").Connections {
		max_workLoad.Connections = server.GetServerConnections()
	}

	if server.QPS > server.WorkLoad.Get("max").QPS {
		max_workLoad.QPS = server.QPS
	}

	if server.GetCPUUsageFromThreadsPool() > server.WorkLoad.Get("max").CpuThreadPool {
		max_workLoad.CpuThreadPool = server.GetCPUUsageFromThreadsPool()
	}

	server.WorkLoad.Set("max", max_workLoad)
}

func (server *ServerMonitor) CpuFromStatWorkLoad(start_time time.Time) time.Time {
	if server.WorkLoad.Get("current").BusyTime != "" {

		old_cpu_time := server.WorkLoad.Get("current").CpuUserStats
		current_workLoad := server.WorkLoad.Get("current")
		new_cpu_usage, _ := server.GetCPUUsageFromStats(start_time)
		current_workLoad.BusyTime, _ = server.GetBusyTimeFromStats()
		current_workLoad.CpuUserStats = new_cpu_usage
		server.WorkLoad.Set("current", current_workLoad)

		if old_cpu_time != 0 {
			avg_workLoad := server.WorkLoad.Get("average")
			avg_workLoad.CpuUserStats = (current_workLoad.CpuUserStats + old_cpu_time) / 2
			server.WorkLoad.Set("average", avg_workLoad)
		}
		if current_workLoad.CpuUserStats > server.WorkLoad.Get("max").CpuUserStats {
			max_workLoad := server.WorkLoad.Get("max")
			max_workLoad.CpuUserStats = current_workLoad.CpuUserStats
			server.WorkLoad.Set("max", max_workLoad)

		}
		return time.Now()

	} else {
		current_workLoad := server.WorkLoad.Get("current")
		current_workLoad.BusyTime, _ = server.GetBusyTimeFromStats()
		server.WorkLoad.Set("current", current_workLoad)
		return time.Now()
	}
}

func (server *ServerMonitor) GetWorkingOrchestratorNode() error {
	cluster := server.ClusterGroup
	if cluster.GetOrchestrator() != config.ConstOrchestratorOpenSVC {
		return nil
	}

	srvname := server.ServiceName

	svc := cluster.OpenSVCConnect()
	agents, err := svc.GetServiceNodeFromState(srvname)
	if err != nil {
		return fmt.Errorf("unable to get database agent from OpenSVC: %v", err)
	}

	if len(agents) == 0 {
		return fmt.Errorf("no database agents found for service %s", srvname)
	}

	server.workingAgentMu.Lock()
	defer server.workingAgentMu.Unlock()
	if !slices.Contains(agents, server.Agent) {
		server.WorkingAgent = agents[0]
	} else {
		server.WorkingAgent = server.Agent
	}

	return nil
}

// refreshResolvedIP keeps IP current for GetServerFromURL's IP-based match
// (server.IP == url / server.IP+":"+server.Port == url, cluster/cluster_get.go)
// and for ServerMonitor.RuntimeAPIAddr (cluster/srv_get.go), which
// haproxy-mode=runtimeapi's Runtime API reconciliation drives HAProxy with
// once haproxy-api-bootstrap-servers is enabled. SetCredential()
// (cluster/srv_set.go) already resolves it via this same
// dbhelper.CheckHostAddr() call -- but only once, at server setup. Nothing
// ever refreshed it again afterward, so it went stale the moment a server's
// real address changed.
//
// This matters because haproxy-mode=externalcheck's checkmaster/checkslave
// scripts are invoked by HAProxy with $3 set to the check's *resolved*
// server address (HAProxy's own external-check substitution semantics), not
// the hostname configured in haproxy.cfg -- so the script's callback URL
// contains a raw IP, and GetServerFromURL needs a current IP to match it
// against. Live-reproduced against a real Kubernetes Deployment (not even a
// StatefulSet, so every pod recreation gets a brand-new overlay IP from the
// CNI pool): after a pod restart, checkmaster/checkslave's lookup for that
// server started returning "Node not Found" indefinitely, since IP still
// held whatever SetCredential() resolved at the old address -- HAProxy kept
// reporting a genuinely healthy server as DOWN (or excluded it from the
// write backend after a failover). OpenSVC/Docker containers rarely trigger
// this, since their addresses are typically stable across restarts;
// Kubernetes Pods are the opposite by design, which is why this was never
// caught before.
//
// Called from Ping() only on a down-to-up transition (server.IsDown() was
// true a moment ago, and this Ping() just got a working connection) -- not
// on every tick. A server's address has no reason to change while it stays
// continuously reachable; the moment that actually matters is exactly a
// reconnect after an outage, which is also when a Kubernetes pod restart
// would have handed it a new one. This keeps the DNS lookup rare in a
// healthy cluster instead of paying it every monitoring-ticker for every
// server. Also gated by monitoring-resolve-server-ip (default true), for an
// operator who doesn't use haproxy-mode=externalcheck/runtimeapi and wants
// to skip this lookup entirely even on reconnects.
//
// CheckHostAddr itself already short-circuits a literal-IP Host (nothing to
// resolve) and bounds the lookup with cluster.Conf.DNSTimeout, so a
// slow/unreachable resolver can't stall Ping(). A resolution failure here is
// a no-op (best-effort refresh -- must never turn into a new failure mode
// for Ping() itself, and must never clear a last-known-good IP just because
// the resolver hiccuped once).
func (server *ServerMonitor) refreshResolvedIP() {
	if server.Host == "" {
		return
	}
	cluster := server.ClusterGroup
	ip, err := dbhelper.CheckHostAddr(server.Host, cluster.Conf.DNSTimeout)
	if err != nil || ip == "" {
		return
	}
	if ip != server.IP {
		server.IP = ip
	}
}

// refreshReplicationParallelism recomputes the replication parallelism signal from the
// current and previous status/variables snapshots (pure: no I/O, unit-tested).
//
// ReplicationGroupCommitSize = ΔBinlog_commits / ΔBinlog_group_commits over the tick: the
// average binlog group commit size. Transactions that committed in the same group are known
// conflict-free, so this is the number of workers a slave can use in parallel on this
// master's binlog in conservative mode (optimistic goes further; this stays the floor).
// Graphed against the workers configured (ReplicationParallelThreads); drives the future
// tuner (#1806). MariaDB-only: MySQL/Percona expose neither counter, so the value stays 0
// there (the graph title says so). Reset to 0 whenever the delta cannot be computed (no
// previous snapshot, no commit in the tick, counter reset) so a missed tick never leaves a
// stale reading in place.
//
// ReplicationParallelThreads = slave_parallel_threads (MariaDB) or slave_parallel_workers
// (MySQL), the workers configured to consume that concurrency.
func (server *ServerMonitor) refreshReplicationParallelism() {
	server.ReplicationGroupCommitSize = 0
	if server.Status != nil && server.PrevStatus != nil {
		if _, ok := server.PrevStatus.CheckAndGet("BINLOG_GROUP_COMMITS"); ok {
			dg := server.GetStatusDeltaValue("BINLOG_GROUP_COMMITS")
			dc := server.GetStatusDeltaValue("BINLOG_COMMITS")
			// GetStatusDeltaValue does not guard against a counter reset (restart): both
			// deltas must be non-negative, and no group means no ratio.
			if dg > 0 && dc >= 0 {
				server.ReplicationGroupCommitSize = float64(dc) / float64(dg)
			}
		}
	}
	if server.Variables == nil {
		return
	}
	if v, ok := server.Variables.CheckAndGet("SLAVE_PARALLEL_THREADS"); ok {
		server.ReplicationParallelThreads, _ = strconv.ParseInt(v, 10, 64)
	} else if v, ok := server.Variables.CheckAndGet("SLAVE_PARALLEL_WORKERS"); ok {
		server.ReplicationParallelThreads, _ = strconv.ParseInt(v, 10, 64)
	}
}

// replacedPoolGrace: a global pool replaced by Ping is closed after this delay, enough for
// the queries already running on it to finish.
const replacedPoolGrace = 30 * time.Second

// linksUseGTID: one of the links replicates by MariaDB GTID (Slave_Pos or Current_Pos): a native
// channel in GTID mode, or a CDC feed (its row says Slave_Pos: it captures and applies by GTID).
func linksUseGTID(links ReplicationList) bool {
	for _, r := range links {
		if m := r.Row().UsingGtid.String; m == "Slave_Pos" || m == "Current_Pos" {
			return true
		}
	}
	return false
}
