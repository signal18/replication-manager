// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"hash/crc64"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/signal18/replication-manager/plugins/orchestrators"
	replwire "github.com/signal18/replication-manager/plugins/replication/wire"

	"github.com/bluele/logrus_slack"

	"github.com/pelletier/go-toml"
	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/cluster/nbc"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/credstore"
	"github.com/signal18/replication-manager/config/manager"
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/plugins/logs"
	"github.com/signal18/replication-manager/plugins/signature"
	"github.com/signal18/replication-manager/router/maxscale"
	"github.com/signal18/replication-manager/utils/alert/mailer"
	"github.com/signal18/replication-manager/utils/alert/pushover"
	"github.com/signal18/replication-manager/utils/alert/slackman"
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/signal18/replication-manager/utils/cron"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/s18log"
	sharedlog "github.com/signal18/replication-manager/utils/s18log/shared"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/signal18/replication-manager/utils/tty"
	clog "github.com/sirupsen/logrus"
	log "github.com/sirupsen/logrus"
	logsql "github.com/sirupsen/logrus"
)

var clusterError = config.ClusterError

// A Clusters is a collection of Cluster objects
//
// swagger:response clusters
type ClustersResponse struct {
	// Cluster information message
	// in: body
	Body []Cluster
}

// A Cluster has all the information associated with the configured cluster model
// and its servers.
//
// swagger:response cluster
type ClusterResponse struct {
	// Cluster information message
	// in: body
	Body Cluster
}

type Cluster struct {
	// Galera SST unix_socket account upkeep (#1960, CheckGaleraSSTAccount): last
	// creation attempt and the open ERR00114 text while it fails. Read and written by the
	// monitor tick only: no lock; a reader outside the tick must add one.
	galeraSSTAccountLastTry time.Time
	galeraSSTAccountErr     string

	OsUser          *user.User `json:"-"`
	Name            string     `json:"name" groups:"apps,web"`
	Tenant          string     `json:"tenant" groups:"web"`
	WorkingDir      string     `json:"workingDir" groups:"web"`
	Servers         serverList `json:"servers" groups:"apps"`
	LogSlaveServers []string   `json:"logSlaveServers" groups:"web" ` //To store slave with log-slave-updates
	ServerIdList    []string   `json:"dbServers" groups:"web"`
	Crashes         crashList  `json:"dbServersCrashes" groups:"web"` //This will be purged on all db node up
	FailoverHistory crashList  `json:"failoverHistory" groups:"web"`  //This will be used for PITR
	Apps            appList    `json:"apps" groups:"apps" `
	AppIdList       []string   `json:"appServers" groups:"web"`
	Proxies         proxyList  `json:"proxies" groups:"apps"`
	ProxyIdList     []string   `json:"proxyServers" groups:"web"`
	FailoverCtr     int        `json:"failoverCounter" groups:"web"`
	FailoverTs      int64      `json:"failoverLastTime" groups:"web"`
	// Orchestrators are the cluster's orchestrator backends by name (newOrchestratorList);
	// read through Orchestrator() and orchestrator(server), never directly.
	Orchestrators      map[string]Orchestrator `json:"-"`
	orchestratorsMutex sync.RWMutex            `json:"-"`
	serviceRefs        serviceRefs             `json:"-"` // the services the descriptions handed to the orchestrator resolve to (orchestrator_service.go)
	// orchestratorFailures are the orchestrator actions that failed, by target@action, until the
	// same action succeeds, and the host actions a refused executable was not asked, by
	// refused:<orchestrator>:target@action, until it is accepted (ERR00149, orchestrator_script.go)
	orchestratorFailures sync.Map `json:"-"`
	// provScriptFailures are the client's pre and post scripts that failed, by target@key, until
	// the same script succeeds on the target or its key is emptied (prov_action_scripts.go): one
	// entry per service and key at most
	provScriptFailures sync.Map `json:"-"`
	// provScriptLegacyWarned: the script keys whose former name was warned about, once each
	provScriptLegacyWarned sync.Map `json:"-"`
	// secretsWithheld are the secrets the last saves of the config files left out, by file: they
	// could not be encrypted (no key) and are never written in clear (ERR00151, F9)
	secretsWithheld config.WithheldSecrets
	// ReplicationPlugins are the cluster's replication plugins by name
	// (newReplicationPluginList); read through ReplicationPlugin(name), never directly.
	ReplicationPlugins      map[string]ReplicationPlugin `json:"-"`
	replicationPluginsMutex sync.RWMutex                 `json:"-"`
	// hostStepDeadlines: server URL -> the one deadline of a rolling host step (the reboot
	// and the wait for the host share it, cluster_roll_host.go)
	hostStepDeadlines sync.Map `json:"-"`
	// hostVMCreateMutex serialises the clone, configuration and start of the VMs of the servers,
	// and their deletion (prov_proxmox_host.go): the next free id of the hypervisor is the same
	// for two clones asked at once, and two starts or deletions at once on an SDN VNet contend
	// for its IPAM, DHCP and DNS.
	hostVMCreateMutex sync.Mutex `json:"-"`
	// hostVMsMutex guards the read-modify-write of prov-db-host-vmids by the VM creation and
	// destruction, which run for several servers at once.
	hostVMsMutex sync.Mutex `json:"-"`
	// MasterChangeTs is when the CURRENT master was designated in this process (failover,
	// switchover, or first discovery). Anchors the rejoin staleness guards (#1793): a crash
	// record older than this names a loser that is no longer relevant to the live master.
	MasterChangeTs    int64  `json:"masterChangeTs" groups:"web"`
	Status            string `json:"activePassiveStatus" groups:"web"`
	IsSplitBrain      bool   `json:"isSplitBrain" groups:"web"`
	IsSplitBrainBck   bool   `json:"-"`
	SplitBrainStartTs int64  `json:"splitBrainStartTs" groups:"web"` // unix ts when the current/last split brain began; used to filter a peer crash to THIS split

	injectTrafficTableReady       map[string]bool                `json:"-"` // dml marker schema created once per proxy target
	IsFailedArbitrator            bool                           `json:"isFailedArbitrator" groups:"web"`
	arbLoserStreak                int                            // consecutive looser verdicts, see arbitrationLossAccepted (#1929)
	arbUnreachableStreak          int                            // consecutive unreachable arbitrator answers (#1929)
	minorityMasterDrop            atomic.Pointer[ServerMonitor]  // the master the minority fail-safe detaches, dropped by the tick between its phases (applyMinorityMasterDrop)
	IsLostMajority                bool                           `json:"isLostMajority" groups:"web"`
	IsDown                        bool                           `json:"isDown" groups:"web"`
	IsClusterDown                 bool                           `json:"isClusterDown" groups:"web"`
	IsMasterDown                  bool                           `json:"isMasterDown" groups:"web"`
	IsAllDbUp                     bool                           `json:"isAllDbUp" groups:"web"`
	RotatePasswordsRefusal        published[string]              `json:"rotatePasswordsRefusal" groups:"web"` // why rotate-passwords is refused now, empty when allowed (CanRotatePasswords, #2042)
	Credentials                   published[[]CredentialInfo]    `json:"credentials" groups:"web"`            // the database credentials for the GUI, never a password (#2050)
	IsFailable                    bool                           `json:"isFailable" groups:"web"`
	IsPostgres                    bool                           `json:"isPostgres" groups:"web"`
	ToolsVersions                 map[string]string              `json:"toolsVersions" groups:"web"` // local tools found by RefreshToolVersions, tool -> version
	IsProvision                   bool                           `json:"isProvision" groups:"web"`
	IsNeedProxiesRestart          bool                           `json:"isNeedProxiesRestart" groups:"web"`
	IsNeedProxiesReprov           bool                           `json:"isNeedProxiesReprov" groups:"web"`
	IsNeedProxiesConfigChange     bool                           `json:"isNeedProxiesConfigChange" groups:"web"`
	IsNeedDatabasesRestart        bool                           `json:"isNeedDatabasesRestart" groups:"web"`
	SwitchoverLongWriteWait       *LongWriteWait                 `json:"switchoverLongWriteWait" groups:"web"` // tracked fact: a switchover is waiting for long writes on the master; WARN0217 open while non-nil
	IsNeedDatabasesRollingRestart bool                           `json:"isNeedDatabasesRollingRestart" groups:"web"`
	IsNeedDatabasesRollingReprov  bool                           `json:"isNeedDatabasesRollingReprov" groups:"web"`
	IsNeedResourceCapUp           bool                           `json:"isNeedResourceCapUp" groups:"web"` // composed from the per-server plan states: ANY up server over the plan -> RAISE THE PLAN (cap up). Set by CheckResourceCapPlan
	resizerOverride               ResourceResizer                // tests: a fake resizer in place of resourceResizer()
	ResourceGrowRefused           *GrowRefusal                   `json:"resourceGrowRefused" groups:"web"`   // last dynamic over-plan step refused by the ResourceManager gate (nil = none); tracked state, surfaced as ERR00112 in the workload channel
	ConfigDbuPerNode              DBUReading                     `json:"configDbuPerNode" groups:"web"`      // prov-db-* projected through the ratios: the TECHNICAL cap per node (paramétré axis), refreshed each tick
	BackupUnits                   *BKUReading                    `json:"backupUnits" groups:"web"`           // BKU: per-cluster local backup storage vs prov-db-bku (RefreshBackupUnits, every 30 ticks)
	GatewayUnits                  *GWUReading                    `json:"gatewayUnits" groups:"web"`          // GWU: egress through the gateways, month to date (#1872), set by the manager's collector
	BackupArchiveUnits            *BAUReading                    `json:"backupArchiveUnits" groups:"web"`    // BAU: per-cluster remote archive on S3/SFTP, no plan (RefreshBackupUnits, every 30 ticks)
	StatefulUnits                 *StatefulBilling               `json:"statefulUnits" groups:"web"`         // DBU billing of the stateful apps (app-stateful), own line next to computeUnits
	ComputeUnits                  *APUBilling                    `json:"computeUnits" groups:"web"`          // APU billing: apps + proxies, floor 1 per instance, vs prov-service-plan-apu (RefreshComputeBilling, each tick)
	UnitRatios                    map[WorkloadProfile]UnitRatios `json:"unitRatios" groups:"web"`            // the manager's ratios (database/compute/storage): the dashboard's ONLY source for unit arithmetic
	ConfigDbu                     float64                        `json:"configDbu" groups:"web"`             // cluster-wide configured DBU = per-node pivot x #DB nodes; the graph draws it as the "configured" line above the plan
	IsNeedResourceCapDown         bool                           `json:"isNeedResourceCapDown" groups:"web"` // composed: EVERY up server under the plan -> LOWER THE PLAN (cap down); one non-under server breaks it (safe-shrink). Set by CheckResourceCapPlan
	LastDynamicResizeDay          string                         `json:"-"`                                  // YYYY-MM-DD of the last daily-time memory reconcile (DriveDailyDynamicResize); one apply per day per window
	lastDynamicResize             time.Time                      `json:"-"`                                  // last dynamic in-plan grow (DriveDynamicResize); cooldown = one step per scale-up window
	lastDynamicGrowAxis           string                         `json:"-"`                                  // axis of the last dynamic grow ("cpu"/"mem"/"io"); drives the QPS-feedback mem->io escalation
	qpsBeforeDynamicGrow          float64                        `json:"-"`                                  // cluster QPS sampled just before that grow; next window compares to detect a plateau

	logicalVerdict logicalBackupVerdict // the last answer of logicalBackupServesMaster, for WARN0111 (#2398)

	// Per-axis consumed-vs-reference detail is PER SERVER (ServerMonitor.ResourceConsumedOver/UnderConfigAxes for raise/shrink resources, .ResourceConsumedOver/UnderPlanAxes composed here).
	IsNeedDatabasesReprov        bool                `json:"isNeedDatabasesReprov" groups:"web"`
	IsNeedDatabasesConfigChange  bool                `json:"isNeedDatabasesConfigChange" groups:"web"`
	IsNeedAppsReprov             bool                `json:"isNeedAppsReprov" groups:"web"`
	IsGettingSlowLog             bool                `json:"isGettingSlowLog" groups:"web"`
	IsValidBackup                bool                `json:"isValidBackup" groups:"web"`
	IsValidRejoinBackupLogical   bool                `json:"isValidRejoinBackupLogical" groups:"web"`
	IsValidRejoinBackupPhysical  bool                `json:"isValidRejoinBackupPhysical" groups:"web"`
	IsNotMonitoring              bool                `json:"isNotMonitoring" groups:"web"`
	LicenseExpired               bool                `json:"licenseExpired" groups:"web"` // Cloud18 enterprise licence past expiry (#2309): from the signed plugin-licence's ERR00122
	HaveSSHKeyChecked            bool                `json:"-"`
	IsCapturing                  bool                `json:"isCapturing" groups:"web"`
	IsGitPull                    bool                `json:"isGitPull" groups:"web"`
	IsGitPush                    bool                `json:"isGitPush" groups:"web"`
	IsSavingConfig               bool                `json:"-"`
	IsNeedGitPush                bool                `json:"-"`
	IsNeedConfigSave             bool                `json:"-"` // event flag: Save() sets it, the repman config-sync gate consumes it and runs SaveCallBack
	IsExportPush                 bool                `json:"isExportPush" groups:"web"`
	IsAlertDisable               bool                `json:"isAlertDisable" groups:"web"`
	IsIntervention               bool                `json:"isIntervention" groups:"web"`
	InterventionCurrent          *InterventionEntry  `json:"interventionCurrent,omitempty" groups:"web"`
	InterventionHistory          []InterventionEntry `json:"interventionHistory" groups:"web"`
	InterventionSuppressedAlerts int                 `json:"interventionSuppressedAlerts" groups:"web"`
	InterventionPending          *InterventionEntry  `json:"interventionPending,omitempty" groups:"web"`
	IsRefreshStaging             bool                `json:"isRefreshStaging" groups:"web"`
	IsNeedStagingChange          bool                `json:"isNeedStagingChange" groups:"web"`
	IsConfigPathChange           bool                `json:"isConfigPathChange" groups:"web"`
	IsResticQueuePaused          bool                `json:"isResticQueuePaused" groups:"web"`
	BackupSlotsInUse             int                 `json:"backupSlotsInUse" groups:"web"`
	BackupSlotsTotal             int                 `json:"backupSlotsTotal" groups:"web"`
	BackupsInProgress            []BackupProgress    `json:"backupsInProgress" groups:"web"` // live progress of every running backup (cluster_backup_progress.go), refreshed each tick
	SchemaMonitorRequested       int32               `json:"-"`
	Conf                         *config.Config      `json:"config" groups:"apps"`
	Confs                        *config.ConfVersion `json:"-"`
	CleanAll                     bool                `json:"cleanReplication" groups:"web"` //used in testing
	Topology                     string              `json:"topology" groups:"web"`
	Uptime                       string              `json:"uptime" groups:"web"`
	UptimeFailable               string              `json:"uptimeFailable" groups:"web"`
	UptimeSemiSync               string              `json:"uptimeSemisync" groups:"web"`
	MonitorSpin                  string              `json:"monitorSpin" groups:"web"`
	WorkLoad                     config.WorkLoad     `json:"workLoad" groups:"web"`
	DockerRepos                  []config.DockerRepo `json:"-"`
	Logrus                       *log.Logger         `json:"-"`
	LogPushover                  *log.Logger         `json:"-"`
	Log                          s18log.HttpLog      `json:"-" groups:"web"`
	LogTask                      s18log.HttpLog      `json:"-" groups:"web"`
	LogSecurity                  s18log.HttpLog      `json:"-" groups:"web"`
	LogWorkload                  s18log.HttpLog      `json:"-" groups:"web"`
	LogDDL                       s18log.HttpLog      `json:"-" groups:"web"`
	LogVariableChange            s18log.HttpLog      `json:"-" groups:"web"`
	// LogSchema is a dedicated rotating buffer for schema advisory findings, mirrors LogSecurity/LogWorkload.
	LogSchema           s18log.HttpLog             `json:"-" groups:"web"`
	LogSlack            *slackman.SlackManager     `json:"-"`
	JobResults          *config.TasksMap           `json:"jobResults" groups:"web"`
	FalsePositiveChecks published[map[string]bool] `json:"falsePositiveChecks" groups:"web"` // the failover checks of the last tick (CheckFailed), one map per tick, never changed once stored: the cluster JSON reads it while the tick runs
	Grants              map[string]string          `json:"-"`
	Roles               map[string]string          `json:"-"`
	tlog                *s18log.TermLog            `json:"-"`
	htlog               *s18log.HttpLog            `json:"-"`
	SQLGeneralLog       s18log.HttpLog             `json:"sqlGeneralLog" groups:"web"`
	SQLErrorLog         s18log.HttpLog             `json:"sqlErrorLog" groups:"web"`
	MonitorType         map[string]string          `json:"monitorType" groups:"web"`
	TopologyType        map[string]string          `json:"topologyType" groups:"web"`
	FSType              map[string]bool            `json:"fsType" groups:"web"`
	DiskType            map[string]string          `json:"diskType" groups:"web"`
	VMType              map[string]bool            `json:"vmType" groups:"web"`
	AppS3Providers      []string                   `json:"appS3Providers" groups:"web"`
	GatewayConflicts    map[string]string          `json:"gatewayConflicts" groups:"web"`
	// s3Providers groups S3 provider state and locking primitives in one place.
	// Use the accessor methods (Add/Remove/Update/GetS3ProvidersSnapshot) and
	// CRUD transaction lock helpers instead of direct field mutation.
	s3Providers    s3ProviderState
	backupMount    backupMount                // the backups folder mount (#2091)
	snapbackMu     sync.Mutex                 // guards snapbacks
	snapbacks      map[string]*SnapbackState  // server URL -> its backup directory's snapback (#2091), nil until read
	vsnap          volumeSnapshots            // the last volume snapshot action of each server (#2443)
	binlogGapMu    sync.Mutex                 // guards binlogGaps and binlogInSnapshotFile
	binlogGaps     map[string]*BinlogGap      // server URL -> its lost binlog continuity in the archive (#2091), nil until read
	catalogueSave  sync.Mutex                 // one save of the catalogue at a time (the tick's and a verification's): an older read of the records never overwrites a newer write
	catalogueMu    sync.Mutex                 // guards catalogueSaved
	catalogueSaved map[string][]byte          // global backup catalogue file -> its content last written (#2091)
	catalogueRun   catalogueRebuildState      // the catalogue's rebuild from the archives (#2091), guarded by catalogueMu
	gatewayUnitsMu sync.Mutex                 // guards GatewayUnits: the gateway collector never waits on the cluster lock a tick holds (#2196)
	rejoinMarkerMu sync.Mutex                 // orders the FailoverHistory slice swaps of the rejoin outcomes and the reads of the one-shot guard, the re-arm and LatestCrashURL (#2226); other readers (the JSON) read it as before. A leaf lock: nothing else is taken under it
	BackupMount    BackupMountState           `json:"backupMount" groups:"web"` // its state, for the Backup settings
	Agents         []Agent                    `json:"agents" groups:"web"`
	AgentMaxFreq   map[string]int64           `json:"-"`
	hostList       []string                   `json:"-"`
	proxyList      []string                   `json:"-"`
	clusterList    map[string]*Cluster        `json:"-"`
	clusterOrder   []string                   `json:"-"` // ClusterList order; index = ownership priority
	deprecatedKeys map[string]map[string]bool `json:"-"`
	slaves         serverList                 `json:"slaves" groups:"apps"`
	master         *ServerMonitor             `json:"master" groups:"apps"` // never written by the tick's parallel phases; read once (GetMaster, #2560)
	oldMaster      *ServerMonitor             `json:"oldmaster" groups:"web"`
	vmaster        *ServerMonitor             `json:"vmaster" `
	StagingServer  *ServerMonitor             `json:"-" groups:"web"`
	mxs            *maxscale.MaxScale         `json:"-"`
	CheckSumConfig map[string]hash.Hash       `json:"-"`
	// sb*FailUntil (unix seconds) sever this cluster's individual links on
	// this instance for split-brain testing — see cluster_splitbrain_simulator.go. Runtime
	// state only, never persisted.
	sbDatabaseFailUntil   int64 `json:"-"`
	sbArbitratorFailUntil int64 `json:"-"`
	sbMasterFailUntil     int64 `json:"-"`
	// sbMasterFailURL pins the sim master-cut to the server that was master when
	// SimulateMasterFailure was called, so the cut stays on that physical box for
	// the whole split instead of migrating to whoever GetMaster() is now (which
	// would release the isolated old master the instant a failover promotes a
	// replica, letting the majority revert its own election).
	sbMasterFailURL atomic.Value `json:"-"`
	// sbMinorityUntil — SimulateMinority (a LOCAL call: simulator state lives in this
	// process only and never replicates, so whichever instance ran it IS the minority)
	// marks this side minority; it cuts its own arbitrator link and yields to standby.
	// Timed like every other cut: a real outage resolves too, it is just a question of
	// time — the simulation ends when all cuts time out (or on explicit restore).
	sbMinorityUntil int64 `json:"-"`
	// sbServerFailURLs — per-host DB cuts (SimulateServerFailure), url -> unix until:
	// the data-plane counterpart of the master cut for NON-master hosts, so the minority
	// scenario can also lose the majority-side databases (a real partition cuts the wire
	// in both directions). Guarded by sbServerFailMu.
	sbServerFailMu sync.Mutex `json:"-"`
	// reprovReconcileMu: one ReconcileReprovWithDynamicResource run at a time (#1970).
	reprovReconcileMu sync.Mutex       `json:"-"`
	sbServerFailURLs  map[string]int64 `json:"-"`
	// sbSlaveIOStoppedURLs — io_threads the sim REALLY stopped (op 5/6 STOP SLAVE
	// IO_THREAD), url -> unix until. Unlike every other cut, which only fakes a view
	// via a flag and needs no undo, this is a real DB side effect: it must be tracked
	// so it can be (a) auto-restored with START SLAVE when the timer expires or the sim
	// is cleared and (b) surfaced (VSPLIT0007) as simulation-induced, so an operator and
	// repman's own monitoring never mistake it for a genuine SlaveErr. Guarded by
	// sbServerFailMu (shares the lock with sbServerFailURLs — same lifecycle).
	sbSlaveIOStoppedURLs map[string]int64 `json:"-"`
	// eventProv is the config event log provenance table: where the current
	// value of each saved key came from (echo subtraction + LWW). See
	// cluster_eventlog.go and doc/implementation/config/CONFIG_EVENT_LOG.md.
	eventProv     map[string]EventProvenanceEntry `json:"-"`
	eventProvLock sync.Mutex                      `json:"-"`
	//dbUser                        string                      `json:"-"`
	//oldDbUser string `json:"-"`
	//dbPass                        string                      `json:"-"`
	//oldDbPass string `json:"-"`
	//rplUser                   string                      `json:"-"`
	//rplPass                   string                      `json:"-"`
	//proxysqlUser              string                      `json:"-"`
	//proxysqlPass              string                      `json:"-"`
	StateMachine         *state.StateMachine `json:"stateMachine" groups:"web"`
	SecurityStateMachine *state.StateMachine `json:"securityStateMachine" groups:"web"`
	// WorkloadStateMachine tracks workload/performance findings from Graphite spike-detection
	// plugins (WORKLOAD severity). Kept separate from the HA StateMachine so performance
	// noise does not obscure operational cluster health or trigger false failover gates.
	WorkloadStateMachine *state.StateMachine `json:"workloadStateMachine" groups:"web"`
	// SchemaStateMachine tracks schema advisory findings from schema plugins
	// (wire v3 Tables snapshot): engine/row-format inventory tags (SCHTAG),
	// row-size risks and future DDL/table-diff findings (SCH).
	SchemaStateMachine *state.StateMachine `json:"schemaStateMachine" groups:"web"`
	// ConfigStateMachine tracks configuration findings: deprecated variables
	// (WARN0159/0160) and pending compliance modulesets (WARN0168).
	ConfigStateMachine *state.StateMachine `json:"configStateMachine" groups:"web"`
	// tagRefusals: the tags refused to a consumer while another holds a conflicting one (WARN0382)
	tagRefusals tagRefusals
	// volumeResizeRefusals: the volumes the orchestrator refused to grow to the size of their
	// pushed service definition (WARN0384, prov_opensvc_volume_push.go)
	volumeResizeRefusals volumeResizeRefusals
	// SecurityStates is a snapshot of all open security findings from the current monitoring
	// tick, serialised into the cluster JSON for the dashboard (SecurityStateMachine.CurState
	// has json:"-" so it cannot be read directly). Updated by CheckLogPlugins.
	SecurityStates []state.State `json:"securityStates" groups:"web"`
	// SecurityRemediations is the current remediation plan for all open security findings.
	// Populated alongside SecurityStates in CheckLogPlugins so the dashboard gets
	// AutoFixable flags, fix tags, and risk levels without a separate API call.
	// This is the authoritative source — the UI must not duplicate autoFixable logic.
	SecurityRemediations RemediationPlan `json:"securityRemediations" groups:"web"`
	// WorkloadRemediations is the current remediation plan for actionable workload advisories.
	// Populated alongside WorkloadStates in CheckLogPlugins.
	WorkloadRemediations RemediationPlan `json:"workloadRemediations" groups:"web"`
	// ConfigRemediations is the remediation plan for actionable config states (WARN0234).
	ConfigRemediations RemediationPlan `json:"configRemediations" groups:"web"`
	// StateRemediations is the remediation plan for actionable operational states (WARN0255,
	// WARN0256 a snapback), shown next to them in the health alerts.
	StateRemediations RemediationPlan `json:"stateRemediations" groups:"web"`
	// BinlogLimit is the binlog size limit in force on the primary (#2142): the plan's under the
	// dynamic config, else the binlog budget; shown under force-binlog-purge-total-size.
	BinlogLimit *BinlogLimit `json:"binlogLimit,omitempty" groups:"web"`
	// WorkloadStates is a snapshot of all open workload findings from the current monitoring
	// tick. Updated by CheckLogPlugins after all servers have been evaluated.
	WorkloadStates []state.State `json:"workloadStates" groups:"web"`
	SchemaStates   []state.State `json:"schemaStates" groups:"web"`
	ConfigStates   []state.State `json:"configStates" groups:"web"`
	SecurityScore  SecurityScore `json:"securityScore" groups:"web"`
	// Set by dbjob SSH scripts scanning my.cnf/.my.cnf on DB servers
	SecurityClearPwdConfig bool `json:"securityClearPwdConfig"`
	// Set by dbjob SSH scripts scanning .bash_history/.mysql_history on DB servers
	SecurityClearPwdHistory bool `json:"securityClearPwdHistory"`
	// SecurityLogrus is a dedicated logrus.Logger that writes to security.log.
	// Set by the server on cluster init. Nil when no log-file is configured.
	SecurityLogrus *log.Logger `json:"-"`
	// WorkloadLogrus is a dedicated logrus.Logger that writes to workload.log.
	// Set by the server on cluster init. Nil when no log-file is configured.
	WorkloadLogrus *log.Logger `json:"-"`
	// SchemaLogrus is a dedicated logrus.Logger that writes to schema.log.
	SchemaLogrus *log.Logger `json:"-"`
	// MaintenanceLogrus is a dedicated logrus.Logger that writes to maintenance.log.
	// Receives ConstLogModMaintenance events: backup, SST, task execution, purge, etc.
	// Set by the server on cluster init. Nil when no log-file is configured.
	MaintenanceLogrus           *log.Logger          `json:"-"`
	runOnceAfterTopology        bool                 `json:"-"`
	logPtr                      *os.File             `json:"-"`
	termlength                  int                  `json:"-"`
	runUUID                     string               `json:"-"`
	cfgGroupDisplay             string               `json:"-"`
	RepMgrVersion               string               `json:"-"`
	RepMgrFullVersion           string               `json:"-"`
	RepMgrReleaseLine           string               `json:"-"`
	RepMgrRestartTime           int64                `json:"-"`
	RepMgrHostname              string               `json:"-"`
	exitMsg                     string               `json:"-"`
	exit                        atomic.Bool          `json:"-"`
	proxysqlBootstrapDue        atomic.Bool          `json:"-"` // the cluster became Active: the next monitoring pass runs the ProxySQL bootstrap, which writes nothing on a standby (#2544)
	replPluginTomlsRendered     atomic.Bool          `json:"-"` // the plugin TOMLs rendered from the settings once since this process started (CheckReplicationPlugins)
	checksumCancel              atomic.Uint64        `json:"-"` // bumped by CancelTableChecksum: a running table checksum started before ends NA (#2465)
	checksumFailures            sync.Map             `json:"-"` // schema.table -> why its last checksum failed, WARN0342 while set (#2465)
	checksumRunning             atomic.Int32         `json:"-"` // table checksums and loops over the tables running (ChecksumIsRunning)
	backupSlotsHeld             atomic.Int32         `json:"-"` // global backup slots taken by this cluster's backups
	stopOnce                    sync.Once            `json:"-"`
	backupEncryptionCleanupOnce sync.Once            `json:"-"`
	canFlashBack                bool                 `json:"-"`
	canResticFetchRepo          bool                 `json:"-"`
	failoverCond                *nbc.NonBlockingChan `json:"-"`
	switchoverCond              *nbc.NonBlockingChan `json:"-"`
	rejoinCond                  *nbc.NonBlockingChan `json:"-"`
	bootstrapCond               *nbc.NonBlockingChan `json:"-"`
	altertableCond              *nbc.NonBlockingChan `json:"-"`
	addtableCond                *nbc.NonBlockingChan `json:"-"`
	statecloseChan              chan state.State     `json:"-"`
	switchoverChan              chan bool            `json:"-"`
	net                         *netStore            `json:"-"` // internal network readings per unit (cluster_net.go); on the cluster so a reload never wipes the counters
	netOnce                     sync.Once            `json:"-"`
	wait                        *waitStore           `json:"-"` // cgroup wait readings per server (srv_wait.go)
	waitOnce                    sync.Once            `json:"-"`
	bootstrapDR                 bootstrapDRState     `json:"-"` // DR replication-manager URL offered to init containers (bootstrap_dr.go)
	backupProgress              sync.Map             `json:"-"` // key server/kind -> *BackupProgress (cluster_backup_progress.go)
	backupDiscoveries           sync.Map             `json:"-"` // key server URL: a backup folder discovery runs (backup_discovery.go)
	restartsRunning             sync.Map             `json:"-"` // key server URL: a restart of that server runs in the background (CheckRestartContainerCookies); by URL, since the monitor may replace a server object while its restart waits
	// backup discovery (#2073): the candidates of each server's last discovery (key server URL,
	// a *backupCandidateSet replaced whole), the outcome of a Register (key artifact path, a
	// backupRegisterResult: a path names one server, each server's backup folder holding its
	// host_port, GetMyBackupDirectoryPath), the registered discovered backups whose file changed (key backup
	// id, a *BackupRegistrationChange), and the change check running
	backupCandidates           sync.Map               `json:"-"`
	backupRegisterResults      sync.Map               `json:"-"`
	backupChanges              sync.Map               `json:"-"`
	backupRegistrationChecking atomic.Bool            `json:"-"`
	injectTrafficInFlight      atomic.Bool            `json:"-"` // traffic marker injection running in the background (cluster_inject_traffic.go)
	galeraLastNodeUnknown      atomic.Bool            `json:"-"` // several Galera nodes were up when the last seen were lost: the last to leave is unknown (WARN0317)
	galeraProvisionBootstrap   atomic.Pointer[string] `json:"-"` // Galera bootstrap node URL kept during a full provision (galera_bootstrap.go)
	dbServicesRemoved          atomic.Bool            `json:"-"` // the last unprovision removed every database service (removed or not found), none provisioned since (dbServicesGone, #2643)
	injectTrafficSince         atomic.Int64           `json:"-"` // unix time the running injection started
	injectTrafficStopped       atomic.Bool            `json:"-"` // traffic stopped since the last injection: the next one creates the marker table again (#2195)
	injectTrafficErr           atomic.Pointer[string] `json:"-"` // last injection error, re-asserted as ERR00050 every tick until one succeeds
	binlogServerIDs            *binlogServerIDPool    `json:"-"` // replica server-id leases for every binlog consumer (cluster_binlog_serverid.go, #1886)
	binlogServerIDsOnce        sync.Once              `json:"-"`
	resources                  *ResourceManager       `json:"-"` // repman-side RESOURCE authority (see resource_manager.go); injected via SetResourceManager; DBU/APU are unit projections over it, survives ServerMonitor recreation
	// provisioningMutex serialises the provision and unprovision operations of the cluster
	// (#1769): one at a time. The backends return their error (design 2.2, decision 1); the
	// only goroutines of an operation are prov.go's (startServiceOp), each with its own result
	// channel read before the mutex is released. The shared errorChan the backends reported on
	// is gone. See doc/implementation/cluster/ERRORCHAN_PROVISIONING.md.
	provisioningMutex                   sync.Mutex             `json:"-"`
	provisionStopped                    atomic.Pointer[string] `json:"-"` // why the last full provisioning stopped before its end, re-asserted as WARN0391 every tick (prov_failover_state.go)
	dbIdentityLog                       dbIdentityLogState     `json:"-"`
	xbCatalog                           xtrabackupCatalogCache `json:"-"` // what this cluster read of the image catalog for the xtrabackup injection
	testStopCluster                     bool                   `json:"-"`
	replPluginInitCopiesCheckedAt       time.Time              `json:"-"` // the last check of the decrypted split dumps of index inits
	replPluginInitCopyMu                sync.Mutex             // one decrypt-and-swap of an index init's split dump at a time
	fileLogs                            []io.Closer            // the cluster's own file loggers (sql_error.log...), closed by CloseFileLogs
	fileLogsMu                          sync.Mutex
	tickPanic                           atomic.Pointer[tickPanicSeen] `json:"-"` // the last tick that stopped on a panic (ERR00145)
	testSaved                           testSavedConf                 `json:"-"` // the configuration a regression test restores (SaveTestConf/RestoreConf)
	testStartCluster                    bool                          `json:"-"`
	lastmaster                          *ServerMonitor                `json:"-"`
	peerElection                        atomic.Pointer[peerElection]  `json:"-"` // the arbitration peer's last election, for a discovery that knows no master (#2538)
	peerElectionAskedAt                 time.Time                     `json:"-"` // when askPeerElection last asked the peer (ArbitratorHandler only)
	peerElectionAsking                  atomic.Bool                   `json:"-"` // an ask of askPeerElection is running (one at a time)
	peerElectionHint                    string                        `json:"-"` // why the peer's election was last not taken, logged once per change
	benchmarkType                       string                        `json:"-"`
	HaveDBTLSCert                       bool                          `json:"haveDBTLSCert" groups:"web"`
	HaveDBTLSOldCert                    bool                          `json:"haveDBTLSOldCert" groups:"web"`
	HaveAutoTLS                         bool                          `json:"haveAutoTLS" groups:"web"` // set when any server auto-detected require_secure_transport=ON via error 3159
	tlsconf                             *tls.Config                   `json:"-"`
	tlsoldconf                          *tls.Config                   `json:"-"`
	QueryRules                          map[uint32]config.QueryRule   `json:"-"`
	BackupMetaMap                       *backupmgr.BackupMetaMap      `json:"backupList" groups:"web"`
	snapshotMetadata                    *snapshotMetadataManager      `json:"-"`
	reconcileSnapshotMetadataInProgress int32                         `json:"-"`
	SLAHistory                          []state.Sla                   `json:"slaHistory" groups:"web"`
	APIUsers                            map[string]APIUser            `json:"apiUsers" groups:"web"`
	Schedule                            map[string]cron.Entry         `json:"-"`
	scheduler                           *cron.Cron                    `json:"-"`
	debugLineMap                        map[string]int                `json:"-"`
	WaitingRejoin                       int                           `json:"waitingRejoin" groups:"web"`
	WaitingSwitchover                   int                           `json:"waitingSwitchover" groups:"web"`
	WaitingFailover                     int                           `json:"waitingFailover" groups:"web"`
	Configurator                        configurator.Configurator     `json:"configurator" groups:"web"`
	DiffVariables                       []VariableDiff                `json:"diffVariables" groups:"web"`
	inInitNodes                         bool                          `json:"-"`
	initConfigDone                      atomic.Bool                   `json:"-"`
	inBootstrapReplication              atomic.Int32                  `json:"-"` // BootstrapReplication calls running: the monitor does not rejoin (#2174)
	inPasswordRotation                  atomic.Bool                   `json:"-"` // a RotatePasswords is running: it waits for a config save (#2269), a second one is refused
	configSaveWaiters                   atomic.Int32                  `json:"-"` // WaitConfigSaved callers waiting for the config-sync gate
	configSaveAskedAt                   atomic.Int64                  `json:"-"` // unix nanoseconds: the last WaitConfigSaved ask
	configSavedAsOf                     atomic.Int64                  `json:"-"` // unix nanoseconds: the start of the last SaveCallBack that completed, changed or not
	inOptimizeTables                    bool                          `json:"inOptimizeTables" groups:"web"`
	inAnalyzeTables                     bool                          `json:"inAnalyzeTables" groups:"web"`
	inConnectVault                      bool                          `json:"-"`
	CanInitNodes                        bool                          `json:"canInitNodes" groups:"web"`
	errorInitNodes                      error                         `json:"-"`
	benchmarkFailure                    atomic.Value                  `json:"-"` // string: the last benchmark's failure, "" once one runs through (WARN0270)
	sysbenchRun                         sysbenchRun                   `json:"-"` // the running benchmark and its sysbench process, for the stop action
	CanConnectVault                     bool                          `json:"canConnectVault"`
	errorConnectVault                   error                         `json:"-"`
	SqlErrorLog                         *logsql.Logger                `json:"-"`
	SqlGeneralLog                       *logsql.Logger                `json:"-"`
	ResourceResizeLog                   *logsql.Logger                `json:"-"`
	SstAvailablePorts                   published[map[string]string]  `json:"sstAvailablePorts" groups:"web"` // the free SST sender ports, copy on write under sstPortsMu (SSTGetSenderPort): SST jobs take and give back ports from their goroutines while the cluster JSON reads it
	sstPortsMu                          sync.Mutex
	InPhysicalBackup                    bool      `json:"inPhysicalBackup" groups:"web"`
	InLogicalBackup                     bool      `json:"inLogicalBackup" groups:"web"`
	LastConfigSaveToDisk                time.Time `json:"lastConfigSaveToDisk" groups:"web"` // when the datadir <cluster>.toml was last actually written (config persistence observability)
	InBinlogBackup                      bool      `json:"inBinlogBackup" groups:"web"`
	InResticLogicalBackup               bool      `json:"inResticLogicalBackup" groups:"web"`
	InResticPhysicalBackup              bool      `json:"inResticPhysicalBackup" groups:"web"`
	InResticBackup                      bool      `json:"inResticBackup" groups:"web"`
	InRollingRestart                    bool      `json:"inRollingRestart" groups:"web"`
	// rollingReprovMutex serialises RollingReprov against itself. RollingReprov
	// pilots the shared Conf.Autoseed / Conf.AutorejoinMysqldump flags for its
	// duration and restores them via defer; two overlapping runs would corrupt
	// that save/restore (the second captures the first's forced value and can
	// leave autoseed permanently flipped, or restore it mid-flight and
	// reintroduce the #1771 data-loss). Both call sites are unguarded (the API
	// handler and the cron scheduler), so TryLock() this before mutating any
	// flag; a concurrent run is refused rather than interleaved.
	rollingReprovMutex     sync.Mutex               `json:"-"`
	openSVCCert            openSVCCertState         `json:"-"`
	Mailer                 *mailer.Mailer           `json:"-"`
	alertChannelsOnce      sync.Once                // alertChannels(): the registry, built at first use
	alertChannelReg        *alertChannelRegistry    // the alert channels and their queues (alert_channel_registry.go)
	ResticManager          *backupmgr.ResticManager `json:"-"`
	resolvedS3Mode         string                   // probe-resolved S3 mode during auto startup; "" if not yet probed
	MessageChan            chan sharedlog.Message   `json:"-"`
	ErrorConfigs           config.ErrorConfigs      `json:"-"` //To store error config
	Partner                *config.Partner          `json:"partner" groups:"web"`
	ServerGlobals          *ServerGlobals           `json:"-"`
	ConfigManager          *manager.ConfigManager   `json:"-"`
	failSendCount          atomic.Int32             `json:"-"` // written by the mail worker, read by the tick
	MeetUserID             string                   `json:"-"` //To store meet user id
	ServiceTemplates       []string                 `json:"-"` //To store application templates
	DiskStatManager        *misc.DiskStatManager    `json:"diskStat" groups:"web"`
	RefreshTemplateMD5Chan chan *App                `json:"-"`
	LastDelayStatPrint     time.Time
	sync.Mutex
	crcTable               *crc64.Table
	SlavesOldestMasterFile SlavesOldestMasterFile
	SlavesConnected        int
	clog                   *clog.Logger `json:"-"`
	*ClusterGraphite
	VersionsMap           *config.VersionsMap
	SessionManager        *tty.SessionManager `json:"-"`
	SysBenchTpcMResults   []SysBenchTpcResultPerMinute
	SysbenchHistory       SysbenchLog      `json:"sysbenchHistory"  groups:"web"`
	OpenSVCStats          atomic.Value     `json:"-"`
	OrchestratorVersion   string           `json:"-"`
	orchestratorVersionMu sync.RWMutex     `json:"-"`
	lastOrchestratorProbe time.Time        `json:"-"`
	opensvcPoolInfoCache  openSVCPoolCache `json:"-"`
	// k8sNodeHostnameLabels caches node.Name -> the node's "kubernetes.io/hostname"
	// label value, captured during K8SGetNodes' nodes/list so Kubernetes
	// Deployment NodeSelector placement doesn't need a per-node nodes/get call.
	k8sNodeHostnameLabels   map[string]string `json:"-"`
	k8sNodeHostnameLabelsMu sync.RWMutex      `json:"-"`
	// k8sPendingMemoryResizes is server.Id -> *K8sMemoryResizeState (cluster_resize_k8s.go),
	// the Cluster-scoped shadow of every ServerMonitor's pendingK8sMemoryResize.
	// A ServerMonitor is fully recreated on every newServerList() (cluster_topo.go
	// -- called from a live config-set handler, not just startup), which would
	// otherwise silently drop a pending native Kubernetes resize mid-flight. A
	// plain sync.Map, deliberately NOT guarded by Cluster's own embedded
	// sync.Mutex: newServerList() already holds that lock while calling
	// newServerMonitor() for every server, so reusing it here would deadlock.
	k8sPendingMemoryResizes sync.Map `json:"-"`
	// API-token principals registered by the server per request (issue #1835);
	// see cluster_acl_token.go. Plain sync.Map for the same reason as above.
	apiTokenPrincipals sync.Map `json:"-"`
	// Whether a user holds token-create, set by LoadAPIUsers, read by the tick (WARN0251).
	apiTokenIssuer atomic.Bool
	// apiUsersMu guards the APIUsers field. Writers (setAPIUser, deleteAPIUser, LoadAPIUsers)
	// build a new map and swap it in under the write lock, so a map is never written once
	// published (a concurrent map read and write stops the process, #2185 review). Readers take
	// the map through GetAPIUsers, under the read lock: the swap itself is a write of the field,
	// and a reader without the lock races it (each password rotation reloads every cluster's list).
	apiUsersMu sync.RWMutex
	// Per-cluster preserved variables (replaces ProvDBConfigPreserveVars mechanism)
	preservedVars               map[string]string          `json:"-"`
	preservedVarsExcludeServers map[string]map[string]bool `json:"-"` // varName -> {serverID -> true}
	preservedVarsLoaded         bool                       `json:"-"`
	preservedVarsMutex          sync.RWMutex               `json:"-"`
	s3SyncApplyMu               sync.Mutex                 `json:"-"`
	appListEpoch                uint64                     `json:"-"`
	// appListRebuildMu serializes newAppList() (held internally, see app.go).
	appListRebuildMu sync.Mutex `json:"-"`
	// appSectionMu guards the app files the section's load left (APP_CONFIG_SECTION.md):
	// appFilesMigrating, apps/<app>.toml files the next save renames <app>.toml.migrated once
	// their app is in the section; appFileConflicts, why a file is not read (APPERR020).
	appSectionMu      sync.Mutex        `json:"-"`
	appFilesMigrating map[string]string `json:"-"`
	appFileConflicts  map[string]string `json:"-"`
	// The cluster monitor's subscriptions (monitor_subscription.go): the tick is the only
	// scheduler of the servers', proxies' and apps' checks.
	subscriptions   monitorSubscriptions     `json:"-"`
	proxyCheckers   map[string]*proxyChecker `json:"-"`
	proxyCheckersMu sync.Mutex               `json:"-"`
	// The apps' findings, by app, each replaced when that app's check ends (publishAppCheck),
	// and their aggregate, replaced wholesale, that EmitAppErrors reads: never a half-written
	// app. appRefreshEpoch is bumped once per published check.
	appErrStatesMu        sync.Mutex                             `json:"-"`
	appErrStatesByApp     map[string]map[string]state.State      `json:"-"`
	appRefreshEpoch       uint64                                 `json:"-"`
	publishedAppErrStates atomic.Pointer[map[string]state.State] `json:"-"`

	// the last start or stop of the cluster's services (cluster_services_start.go), its outcomes
	// kept as they come. servicesMu is held while a start or a stop is set up, the stop's hold
	// included (servicesHoldMu, then the package's interventionMu, a Save): a GET of the last run
	// may wait behind it, never the monitor, which does not take it. servicesHoldMu serializes the
	// changes of a stop's hold (cluster_services_stop.go); the monitor takes it with TryLock only,
	// never waiting (a busy lock leaves the check to the next tick). Order: servicesMu,
	// servicesHoldMu, interventionMu; never the reverse.
	servicesMu     sync.Mutex
	servicesRun    *ServicesRun
	servicesHoldMu sync.Mutex

	// The apps' checks at a glance (the GUI, APPERR007): the oldest check in flight, the
	// latest end, the longest last duration, the number of apps.
	AppRefreshLastStart      time.Time `json:"appRefreshLastStart" groups:"web"`
	AppRefreshLastEnd        time.Time `json:"appRefreshLastEnd" groups:"web"`
	AppRefreshLastSuccess    bool      `json:"appRefreshLastSuccess" groups:"web"`
	AppRefreshLastDurationMs int64     `json:"appRefreshLastDurationMs" groups:"web"`
	AppRefreshLastError      string    `json:"appRefreshLastError" groups:"web"`
	AppRefreshLastAppCount   int       `json:"appRefreshLastAppCount" groups:"web"`
	// AppRefreshSkippedCount: the apps whose check was still running at this tick (skipped,
	// single-flight per app).
	AppRefreshSkippedCount int `json:"appRefreshSkippedCount" groups:"web"`
	// credChain is the cluster's credential store chain (#2075): CredentialChain
	credChain               *credstore.Chain `json:"-"`
	credChainMu             sync.Mutex       `json:"-"`
	secretVersionStoreMu    sync.Mutex       `json:"-"`
	secretVersionStoreDirty bool             `json:"-"`
	// secretKv: the versions written to the credential store entries (#2227)
	secretKv secretKvStores `json:"-"`
	// certificates: the background completion of the generated TLS set (WARN0318, #2360)
	certificates certificateCompletion `json:"-"`
	// scheduledRotationSkipped: why the last scheduled password rotation was skipped (#2269)
	scheduledRotationMu      sync.Mutex `json:"-"`
	scheduledRotationSkipped string     `json:"-"`

	// archiveOps: archive name -> a running remove, or its error (#2091)
	archiveOps   map[string]string `json:"-"`
	archiveOpsMu sync.Mutex        `json:"-"`
	// archiveSizes: archive name -> its size as last read, kept in archive-sizes.json;
	// guarded by archiveOpsMu, nil until read
	archiveSizes map[string]ArchiveSize `json:"-"`
	// reloadMu serializes Run()'s per-tick synchronous work (topology
	// discovery, the wg-joined Phase 1/2/3 monitoring work) against
	// ReloadConfig() rebuilding Conf/state machines/Servers out from under
	// it. It is a dedicated mutex, not the embedded sync.Mutex Lock()/
	// Unlock() used throughout this file for short field accesses -- those
	// are called from within a tick's own work, so reusing the embedded
	// mutex here (held for a whole tick) would self-deadlock on the first
	// nested Lock() call. Held only in Run() (runTick), ReloadConfig() and
	// ForgetTopology() (regtests: it waits for the tick in progress, which may
	// be running a failover, #2508); do not acquire it anywhere else, and
	// never from code a tick runs.
	reloadMu sync.Mutex `json:"-"`
	// autoTLSMu guards the HaveAutoTLS write only. Never the cluster mutex: the
	// write happens inside GetNewDBConn, which TopologyDiscover's server Pings
	// call while TopologyDiscover holds cluster.Lock() -- taking it there
	// deadlocked the monitor of curepipe on the first error 3159 (2026-10-14).
	autoTLSMu sync.Mutex `json:"-"`
	// tickWG tracks tickBody's genuinely fire-and-forget goroutines (spawned
	// via trackTickGoroutine) -- the handful not already joined by a local
	// wg.Wait() within the same tick. ReloadConfig() waits on it (while
	// holding reloadMu, so no new tick can add to it concurrently) so a
	// reload never rebuilds Conf/Servers/state machines while one of these
	// is still reading/writing them.
	tickWG sync.WaitGroup `json:"-"`
	// pluginSpikeCache holds the last DetectSpike result per server+plugin pair.
	// Keyed as "serverURL:pluginName". Prevents graphite HTTP on every tick.
	pluginSpikeCache map[string]*logplugin.SpikeCache `json:"-"`
	// wtagCounters accumulates WTAG finding Count/Total across all servers
	// during CheckLogPlugins. Reset each tick, used for cluster-level percentage.
	wtagCounters map[string][2]int64 `json:"-"`
	// pluginRegistry is a per-cluster plugin registry seeded with built-in plugins
	// and extended with external plugins loaded from cluster.WorkingDir/plugins/.
	// Kept separate from GlobalRegistry so that one cluster's external plugins do
	// not pollute the monitoring loop of other clusters.
	pluginRegistry *logplugin.Registry `json:"-"`
	// pluginRejections tracks external plugins rejected on the last reload
	// (binary name -> reason) so CheckPluginRejectionStates can assert one
	// WARN0206 state per plugin type on every monitoring tick.
	pluginRejections    map[string]string `json:"-"`
	pluginPubKeyMissing string            `json:"-"`
	pluginStateLock     sync.Mutex        `json:"-"`
	// dbLogWriterMutex protects dbLogWriters, this cluster's cache of
	// long-lived rotating writers for fetched DB log files. Cluster-scoped
	// (not per-ServerMonitor) and keyed by canonical absolute path (see
	// getDBLogRotatingWriter in srv_job_logs.go): a reload replaces every
	// *ServerMonitor with a fresh instance even when the underlying host is
	// unchanged, so a per-instance cache would otherwise let an old
	// ServerMonitor's in-flight writer and a new ServerMonitor's freshly
	// acquired writer both exist for the same physical file at once.
	// Cluster-scoping and path-keying means the same cache entry is found
	// and reused across that handoff instead.
	dbLogWriterMutex sync.Mutex                   `json:"-"`
	dbLogWriters     map[string]*dbLogWriterEntry `json:"-"`
	// variableDiffSignature is the identity of the last logged variable diff
	// set so MonitorVariablesDiff only logs/persists on real changes.
	variableDiffSignature string `json:"-"`
	// schemaWireTables caches the wire v3 Tables snapshot for plugin requests,
	// rebuilt when the schema monitor refreshes the table dictionary.
	schemaWireTables []logplugin.StdioTable `json:"-"`
	schemaWireLock   sync.RWMutex           `json:"-"`
	initiated        bool

	// create-staging progress and outcome on the new cluster (cluster_staging_create.go, #1988)
	stagingCreation atomic.Pointer[StagingCreation] `json:"-"`

	// storage engine switch progress and outcome (cluster_engine_switch.go, #1999)
	engineSwitch         atomic.Pointer[EngineSwitch]         `json:"-"`
	columnstoreRebalance atomic.Pointer[ColumnstoreRebalance] `json:"-"`
	replPlugins          map[string]*replPluginRunner         `json:"-"` // replication plugins by TOML path (#2015)
	columnstoreFeed      atomic.Pointer[replFeed]             `json:"-"` // the seed's restore feeding replplugin-columnstore (#2015)
	replPluginsMu        sync.Mutex                           `json:"-"`
	replPluginsHeld      map[string]bool                      `json:"-"` // the TOMLs a rebuild or a removal holds stopped, under replPluginsMu
	replPluginLostReload map[string]time.Time                 `json:"-"` // the last reload of each index its store lost (reloadLostStoreIndex), under replPluginsMu
	replSourceRefusedMu  sync.Mutex                           `json:"-"`
	replSourceRefused    map[string]replSourceRefusalSeen     `json:"-"` // the CDC sources refused and since when (replSourceRefusalConfirmed), under replSourceRefusedMu
	// sharedFrontAt, sharedFrontWhy: the last check of the shared fronts (cluster_replplugin_front.go)
	// and why each front it could not make was not made (WARN0379), by schema.table
	sharedFrontAt  time.Time         `json:"-"`
	sharedFrontWhy map[string]string `json:"-"`
	// the cpimport loads armed for the plugins' versions (cluster_replplugin_cpimport.go), by request
	// id, and the servers whose last cpimport preflight failed (WARN0383), under cpimportMu
	cpimportMu        sync.Mutex              `json:"-"`
	cpimportArms      map[string]*cpimportArm `json:"-"`
	cpimportPreflight map[string]string       `json:"-"`
	// parallelViewAt, parallelViewRunning, parallelViewWhy: the last check of the indexes' parallel
	// views (cluster_replplugin_views.go), one at a time, and why each view failed (WARN0380)
	parallelViewAt      time.Time                         `json:"-"`
	ariaPackAt          time.Time                         `json:"-"` // the last look for pending packs (cluster_replplugin_pack.go)
	ariaPackRunning     atomic.Bool                       `json:"-"`
	targetSpaceAt       time.Time                         `json:"-"` // the last write of the plugins' target space (cluster_replplugin_pack.go)
	spiderGlobalsAt     time.Time                         `json:"-"` // the last check of the Spider fronts' globals (cluster_replplugin_pack.go)
	parallelViewRunning atomic.Bool                       `json:"-"`
	parallelViewWhy     atomic.Pointer[map[string]string] `json:"-"`
	replStreamKeys      sync.Map                          `json:"-"` // the keys of each S3 stream TOML (replStreamKeys), by path (cluster_replplugin_s3.go)
	// ReplicationStreamsStatus: the S3 CDC stream ends of the cluster (ReplicationStreams), refreshed
	// each tick: the GUI shows the publish as a replica of the master
	ReplicationStreamsStatus []ReplicationStreamStatus `json:"replicationStreams"`
	// ExternalReplicas: the replicas of the master that are servers of other clusters (child
	// clusters' masters, CDC feeds) and the S3 publish, refreshed each tick (cluster_external_replica.go)
	ExternalReplicas []ExternalReplica `json:"externalReplicas"`
	// ChildServers: the masters of this cluster's child clusters of this instance, the real
	// monitor_rdbms objects of their clusters (their link from this master in their replication row)
	ChildServers []*ServerMonitor `json:"childServers"`
	// CDCLinks: the CDC links of this master to destinations of other instances and its publish
	// no one reads yet, monitor_cdc objects (MONITOR_PLUGIN.md)
	CDCLinks []*CDCLink `json:"cdcLinks"`
	// MonitoredApps: the apps with the Replicator capability (a Valkey and its replicas), shown
	// with the servers by their role (monitor_app_replication.go), rebuilt each tick
	MonitoredApps []*AppMonitorRow `json:"monitoredApps"`
	// Parents: the cluster's parent clusters, of this instance (cluster head) or of another one
	// (the source of its S3 feed, "<cluster> on <uri>"); refreshed with ExternalReplicas
	Parents []RemoteCluster `json:"parents"`
	// the subscribers of the S3 publish, last listed (GetRemoteChildClusters), and its listing running
	replSubscribers        atomic.Value `json:"-"`
	replSubscribersRunning atomic.Bool  `json:"-"`
	// replPublishRoot: the bucket and prefix of the publish's all stream, whose parent holds every
	// index stream of the cluster (and their subscribers)
	replPublishRoot atomic.Pointer[replwire.S3Stream] `json:"-"`
	// the S3 feed's subscriber object: when last written, and its write running
	replSubscriberWritten atomic.Value `json:"-"`
	replSubscriberWriting atomic.Bool  `json:"-"`
	// replStreamResetReading: the stream resets being read or carried out, by TOML path
	replStreamResetReading sync.Map `json:"-"`
	// replStreamUsage: the last count of each stream in its bucket, by TOML path (bounded: one per stream)
	replStreamUsage sync.Map `json:"-"`
	// cdcRemotes: the last read of each CDC link's remote replication-manager (bounded: cdcRemoteMaxEntries)
	cdcRemotes       sync.Map                  `json:"-"`
	analyticCreating atomic.Pointer[time.Time] `json:"-"` // the analytic child's -create running since (CINF0031)
	replManifests    sync.Map                  `json:"-"` // replication plugin manifests read, by binary path, with its modification time
	// backupVerifying holds the backups being verified (#2023): backup id -> level.
	backupVerificationMu sync.Mutex `json:"-"`
	backupVerifying      sync.Map   `json:"-"`
	// backupProofs: the backups whose passed test restore loaded a file still on disk
	// unchanged, a snapshot refreshBackupProofs replaces whole (#2023).
	backupProofs          atomic.Pointer[map[backupProofKey]backupmgr.ArtifactFingerprint] `json:"-"`
	backupProofRefreshing atomic.Bool                                                      `json:"-"`
	// backupVerificationReads holds the backups an on-demand verification reads: backup id
	// -> backupVerificationRead. A backup reusing the file and the archive removal wait.
	backupVerificationReads sync.Map `json:"-"`
	// backupArchiving holds the registered backups ArchiveBackup archives (#2108): backup id,
	// from the request to the end of the push, its test restore first included.
	backupArchiving sync.Map `json:"-"`

	// appCapOverride (tests): the cap in force of an app in place of appCapInForce
	appCapOverride func(app *App) (memMB int, cpuPct int, ok bool)
}

// PluginRegistry returns the per-cluster plugin registry, which contains both
// built-in plugins and any external plugins loaded from the cluster's plugin dir.
func (cluster *Cluster) PluginRegistry() *logplugin.Registry {
	return cluster.pluginRegistry
}

type SlavesOldestMasterFile struct {
	Prefix          string
	Suffix          int
	OldestTimestamp time.Time
	sync.Mutex
}

// The Agent describes the server where the cluster runs on.
// swagger:response agent
type Agent = orchestrators.Agent // plugins/orchestrators: the node an orchestrator runs services on

type Alerts struct {
	Errors   []state.StateHttp `json:"errors"`
	Warnings []state.StateHttp `json:"warnings"`
	Infos    []state.StateHttp `json:"infos"`
}

type Diff struct {
	Server        string `json:"serverName"`
	Role          string `json:"role"`
	VariableValue string `json:"variableValue"`
}

type VariableDiff struct {
	VariableName string `json:"variableName"`
	DiffValues   []Diff `json:"diffValues"`
}

const (
	ConstJobCreateFile string = "JOB_O_CREATE_FILE"
	ConstJobAppendFile string = "JOB_O_APPEND_FILE"
)
const (
	ConstMonitorActif   string = "A"
	ConstMonitorStandby string = "S"
)

const (
	VaultConfigStoreV2 string = "config_store_v2"
	VaultDbEngine      string = "database_engine"
)

type ClusterForm struct {
	ClusterName  string `json:"clusterName"`
	Orchestrator string `json:"orchestrator"`
	Plan         string `json:"plan"`
}

// Init initial cluster definition
func (cluster *Cluster) Init(confs *config.ConfVersion, cfgGroup string, tlog *s18log.TermLog, loghttp *s18log.HttpLog, termlength int, runUUID string, RepMgrVersion string, RepMgrHostname string) error {
	cluster.Conf = new(config.Config)
	cluster.Confs = confs
	cluster.debugLineMap = make(map[string]int)
	cluster.AgentMaxFreq = make(map[string]int64)
	cluster.ServiceTemplates = make([]string, 0)
	cluster.OpenSVCStats.Store([]opensvc.DaemonNodeStats{})
	cluster.MessageChan = make(chan sharedlog.Message, 10)

	go cluster.ConsumeMessageChan()

	*cluster.Conf = confs.ConfInit
	// the archive list, migrated from backup-archive-mode / backup-restic-* (#2077)
	cluster.Conf.MigrateArchives()
	// the credential store entries, vault-* migrated into vault-default (#2227)
	cluster.Conf.MigrateSecretKvs()
	cluster.warnReservedPrefixSecretKvs()
	// the cluster's own scheduler-jobs-exec-remote, not the map parsed for the defaults
	cluster.Conf.ParseJobsExecOverrides()

	cluster.tlog = tlog
	cluster.htlog = loghttp
	cluster.termlength = termlength
	cluster.Name = cfgGroup

	cluster.runUUID = runUUID
	cluster.RepMgrHostname = RepMgrHostname
	cluster.RepMgrVersion = RepMgrVersion

	cluster.InitFromConf()
	cluster.NewClusterGraphite()
	cluster.initiated = true
	return nil
}

func (cluster *Cluster) InitFromConf() {
	defer cluster.LogPanicToFile("cluster")

	cluster.SqlErrorLog = logsql.New()
	cluster.SqlGeneralLog = logsql.New()
	cluster.ResourceResizeLog = logsql.New()
	cluster.crcTable = crc64.MakeTable(crc64.ECMA) // http://golang.org/pkg/hash/crc64/#pkg-constants
	cluster.switchoverChan = make(chan bool)
	// should use buffered channels or it will block
	cluster.statecloseChan = make(chan state.State, 100)
	cluster.snapshotMetadata = newSnapshotMetadataManager(cluster)
	cluster.configureSnapshotMetadataExtractorConcurrency(cluster.Conf.BackupResticMetadataExtractorConcurrency)
	cluster.failoverCond = nbc.New()
	cluster.switchoverCond = nbc.New()
	cluster.rejoinCond = nbc.New()
	cluster.addtableCond = nbc.New()
	cluster.altertableCond = nbc.New()
	cluster.canFlashBack = true
	cluster.CanInitNodes = true
	cluster.canResticFetchRepo = true
	cluster.CanConnectVault = true
	cluster.runOnceAfterTopology = true
	cluster.testStopCluster = true
	cluster.testStartCluster = true
	cluster.BackupMetaMap = backupmgr.NewBackupMetaMap()
	cluster.VersionsMap = config.NewVersionsMap()

	cluster.WorkingDir = cluster.Conf.WorkingDir + "/" + cluster.Name
	opensvc.RemoveLegacyP12Pem(cluster.WorkingDir) // the om3 client's key now lives in <working-dir>/.opensvc-pem
	cluster.InterventionHistory = make([]InterventionEntry, 0)
	cluster.LoadInterventionHistory()
	cluster.LoadSysbenchLog()
	cluster.loadBackupCatalogue() // the backups only in an archive, before the servers read their records (#2091)
	cluster.pluginSpikeCache = make(map[string]*logplugin.SpikeCache)
	cluster.pluginRegistry = logplugin.NewRegistry()
	if cluster.Conf.Arbitration {
		cluster.Status = ConstMonitorStandby
	} else {
		cluster.Status = ConstMonitorActif
	}
	cluster.benchmarkType = "sysbench"
	cluster.Log = s18log.NewHttpLog(200)
	cluster.LogTask = s18log.NewHttpLog(200)
	cluster.LogSecurity = s18log.NewHttpLog(200)
	cluster.LogWorkload = s18log.NewHttpLog(200)
	cluster.LogDDL = s18log.NewHttpLog(200)
	cluster.LogVariableChange = s18log.NewHttpLog(200)
	cluster.LogSchema = s18log.NewHttpLog(200)

	cluster.MonitorType = config.GetMonitorType()
	cluster.TopologyType = config.GetTopologyType()
	cluster.FSType = config.GetFSType()
	cluster.DiskType = config.GetDiskType()
	cluster.VMType = config.GetVMType()
	cluster.Grants = config.GetGrantType()
	cluster.Roles = config.GetRoleType()

	cluster.QueryRules = make(map[uint32]config.QueryRule)
	cluster.Schedule = make(map[string]cron.Entry)
	cluster.JobResults = config.NewTasksMap()
	cluster.CheckSumConfig = make(map[string]hash.Hash)
	cluster.FalsePositiveChecks.Store(make(map[string]bool))
	sstPorts := make(map[string]string)
	lstPort := strings.Split(cluster.Conf.SchedulerSenderPorts, ",")
	for _, p := range lstPort {
		sstPorts[p] = p
	}
	cluster.SstAvailablePorts.Store(sstPorts)

	// Initialize the state machine at this stage where everything is fine.
	cluster.StateMachine = new(state.StateMachine)
	cluster.StateMachine.Init()
	cluster.SecurityStateMachine = new(state.StateMachine)
	cluster.SecurityStateMachine.Init()
	// Prime the heartbeat counter so AddState does not pre-populate OldState on
	// the first call.  The main StateMachine gets heartbeats>0 naturally via
	// SetMasterUpAndSync, but Security/Workload SMs never have SLA methods called
	// on them — leaving heartbeats==0 forever causes GetLastOpenedStates() to
	// always return empty, silencing security.log and workload.log entirely.
	cluster.SecurityStateMachine.SetMasterUpAndSync(false, false, false)
	cluster.WorkloadStateMachine = new(state.StateMachine)
	cluster.WorkloadStateMachine.Init()
	cluster.WorkloadStateMachine.SetMasterUpAndSync(false, false, false)
	cluster.SchemaStateMachine = new(state.StateMachine)
	cluster.SchemaStateMachine.Init()
	cluster.SchemaStateMachine.SetMasterUpAndSync(false, false, false)
	cluster.ConfigStateMachine = new(state.StateMachine)
	cluster.ConfigStateMachine.Init()
	cluster.ConfigStateMachine.SetMasterUpAndSync(false, false, false)
	// k, _ := cluster.Conf.LoadEncrytionKey()
	// if k == nil {
	// 	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "No existing password encryption key")
	// 	cluster.SetState("ERR00090", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(cluster.GetErrorList()["ERR00090"]), ErrFrom: "CLUSTER"})
	// }

	if cluster.Conf.Interactive {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Failover in interactive mode")
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Failover in automatic mode")
	}

	// Replica server-id pool (#1886): go-mysql aborts the process on server-id 0, so a
	// check-binlog-server-id of 0 disables every binlog consumer loudly here instead of
	// killing the daemon the first time one opens a stream.
	if lo, hi := cluster.binlogServerIDPool().Range(); lo == 0 {
		cluster.LogModulePrintf(true, config.ConstLogModPurge, config.LvlErr,
			"check-binlog-server-id=%d disables the replica server-id pool: binlog metadata refresh, event scanning, restore lookups, binlog backup and rejoin fetches will refuse to stream. Set check-binlog-server-id to a positive value.",
			cluster.Conf.CheckBinServerId)
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
			"Replica server-id pool for this instance: %d..%d (check-binlog-server-id %d + instance block %d from hostname %s), leased per binlog consumer",
			lo, hi, cluster.Conf.CheckBinServerId, binlogServerIDInstanceBlock(), binlogServerIDInstanceName())
	}

	//working directory of the cluster is working directory of server and cluster name
	if _, err := os.Stat(cluster.WorkingDir); os.IsNotExist(err) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Creating directory  %s", cluster.WorkingDir)
		os.MkdirAll(cluster.WorkingDir, os.ModePerm)
	}
	cluster.initSnapshotMetadataPersistence()
	if err := cluster.LoadS3Providers(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
			"LoadS3Providers: %v", err)
	}
	cluster.ensureCloud18Provider() // registered to Cloud18: the Cloud18 storage, SSO (#2091)
	cluster.LoadArchivePlugins()    // the external archive plugins' manifests, once per process (#2091)
	cluster.LoadSnapshotPlugins()   // the external snapshot plugins' manifests, once per process (#2443)

	// the newest version the vault entries hold, read once before monitoring begins, for
	// the secrets the local file does not version (#2227 rule 1b, bounded); first, a
	// credential edited in a config file since the last start (rule 9)
	cluster.takeConfigFileCredentials()
	cluster.CredentialChain().Refresh()
	cluster.ReadVaultsAtStart()
	cluster.SetClusterCredentialsFromConfig()
	cluster.LoadAPIUsers()
	cluster.EnsureSystemServiceUser() // `system` API-key service account (derived key) for the app/proxy compute sensor
	cluster.EnsureJobsPrincipal()     // the narrowed identity of the jobs script's tokens (secret-login)
	cluster.SaveAcls()
	cluster.InitMailer()
	cluster.GetPersistentState()

	cluster.LogPushover = log.New()
	cluster.LogPushover.SetFormatter(&log.TextFormatter{FullTimestamp: true})

	if cluster.Conf.PushoverAppToken != "" && cluster.Conf.PushoverUserToken != "" {
		cluster.LogPushover.AddHook(
			pushover.NewHook(cluster.Conf.GetDecryptedValue("alert-pushover-app-token"), cluster.Conf.GetDecryptedValue("alert-pushover-user-token")),
		)
		cluster.LogPushover.SetLevel(log.WarnLevel)
	}

	cluster.LogSlack = slackman.NewSlackManager()
	cluster.LogSlack.SetFormatter(&log.TextFormatter{FullTimestamp: true})
	// Don't write to stdout
	cluster.LogSlack.SetOutput(io.Discard)

	cluster.LogSlack.SetHookConfig("slack", slackman.SlackConfig{
		URL:            cluster.Conf.SlackURL,
		AcceptedLevels: logrus_slack.LevelThreshold(log.InfoLevel), // Send Error, warning and info level (resolved) to slack
		Channel:        cluster.Conf.SlackChannel,
		User:           cluster.Conf.SlackUser,
		Icon:           ":ghost:",
		Timeout:        5 * time.Second,
	})

	cloud18fields := make(map[string]interface{})
	if cluster.Conf.Cloud18Alert {
		cloud18fields["cloud18"] = cluster.Conf.Cloud18Domain + "/" + cluster.Conf.Cloud18SubDomain + "-" + cluster.Conf.Cloud18SubDomainZone
		cloud18fields["client"] = cluster.Conf.Cloud18GitUser
	}

	cluster.LogSlack.SetHookConfig("cloud18", slackman.SlackConfig{
		URL:            cluster.Conf.Cloud18AlertSlackURL,
		AcceptedLevels: logrus_slack.LevelThreshold(log.InfoLevel), // Only send Error level to alert channel
		Channel:        cluster.Conf.Cloud18AlertSlackChannel,
		User:           cluster.Conf.Cloud18AlertSlackUser,
		Icon:           ":ghost:",
		Timeout:        5 * time.Second,
	})

	if cluster.Conf.SlackURL != "" {
		cluster.LogSlack.Activate("slack", true)
	}

	if cluster.Conf.Cloud18 && cluster.Conf.Cloud18Alert && cluster.Conf.Cloud18SubscriptionPlan != "free" {
		cluster.LogSlack.Activate("cloud18", true)
	}

	startMsg := "Replication manager cluster started with version: %s"
	if cluster.initiated {
		startMsg = "Replication manager cluster config reloaded with version: %s"
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "START", startMsg, cluster.Conf.Version)

	// a reload builds the file loggers again: the previous ones closed (their files released,
	// their hooks dropping any line), never kept open and tracked forever
	cluster.CloseFileLogs()
	hookerr, err := s18log.NewRotateFileHook(s18log.RotateFileConfig{
		Filename:   cluster.WorkingDir + "/sql_error.log",
		MaxSize:    cluster.Conf.LogRotateMaxSize,
		MaxBackups: cluster.Conf.LogRotateMaxBackup,
		MaxAge:     cluster.Conf.LogRotateMaxAge,
		Level:      logsql.DebugLevel,
		Formatter: &logsql.TextFormatter{
			DisableColors:   true,
			TimestampFormat: "2006-01-02 15:04:05",
			FullTimestamp:   true,
		},
	})
	if err != nil {
		cluster.SqlErrorLog.WithError(err).Error("Can't init error sql log file")
	}
	cluster.SqlErrorLog.AddHook(hookerr)
	cluster.trackFileLog(hookerr)

	hookgen, err := s18log.NewRotateFileHook(s18log.RotateFileConfig{
		Filename:   cluster.WorkingDir + "/sql_general.log",
		MaxSize:    cluster.Conf.LogRotateMaxSize,
		MaxBackups: cluster.Conf.LogRotateMaxBackup,
		MaxAge:     cluster.Conf.LogRotateMaxAge,
		Level:      logsql.DebugLevel,
		Formatter: &logsql.TextFormatter{
			DisableColors:   true,
			TimestampFormat: "2006-01-02 15:04:05",
			FullTimestamp:   true,
		},
	})
	if err != nil {
		cluster.SqlGeneralLog.WithError(err).Error("Can't init general sql log file")
	}
	cluster.SqlGeneralLog.AddHook(hookgen)
	cluster.trackFileLog(hookgen)

	// Dedicated rotating resource-resize audit log (JSON, one event per line) — the
	// paramétré-axis history of live resource changes, pushed to the BO for DBU /
	// billing reconciliation. Rotated like the sql logs.
	hookresize, err := s18log.NewRotateFileHook(s18log.RotateFileConfig{
		Filename:   cluster.WorkingDir + "/resource_resize.log",
		MaxSize:    cluster.Conf.LogRotateMaxSize,
		MaxBackups: cluster.Conf.LogRotateMaxBackup,
		MaxAge:     cluster.Conf.LogRotateMaxAge,
		Level:      logsql.InfoLevel,
		Formatter: &logsql.JSONFormatter{
			TimestampFormat: "2006-01-02 15:04:05",
		},
	})
	if err != nil {
		cluster.ResourceResizeLog.WithError(err).Error("Can't init resource resize log file")
	}
	cluster.ResourceResizeLog.AddHook(hookresize)
	cluster.trackFileLog(hookresize)

	if loadErr := cluster.LoadAppConfigs(); loadErr != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr,
			"Startup app config load failed (some app configs may not have loaded): %v", loadErr)
	}

	// Configurator generates base configuration from tags, which is overridden by:
	// 1. Cluster-wide preserved variables
	// 2. Server-specific preserved variables

	// Initialize preserved variables before server initialization
	// This replaces the old ProvDBConfigPreserveVars mechanism
	if err := cluster.initPreservedVars(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
			"Failed to pre-initialize preserved variables: %v (will retry on demand)", err)
	}

	// Loading configuration compliances, before the server list: newServerList generates each
	// server's database config with the configurator, which needs its config and its logger (a
	// configurator used before Init panicked on its nil logger while newServerList held the cluster
	// lock, and the whole repman waited on that lock at startup).
	err = cluster.Configurator.Init(*cluster.Conf, cluster.Logrus)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Could not initialize configurator %s", err)
		log.Fatal("missing important file, giving up")
	}

	// the database tags the backend cannot run go (localhost: packages, no docker, no threadpool)
	cluster.serviceOrchestrator().ApplyDatabaseTagDefaults()

	cluster.detachDeadBackupMountAtStart() // the servers read their backups: never through a mount left by a previous run (#2091)
	err = cluster.newServerList()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Could not set server list %s", err)
	}
	if !cluster.initiated {
		cluster.ReconcileRestoredAPIJobs()
	}
	cluster.ClearOldCookies()

	err = cluster.newProxyList()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Could not set proxy list %s", err)
	}
	// prov-orchestrator names a block or a type, whatever path built this config (load, reload,
	// a cluster added at runtime from the instance's defaults)
	if rerr := cluster.Conf.ResolveOrchestrator(cluster.Conf.ConfiguredOrchestrator()); rerr != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "%s: no provisioning action until it names an orchestrator", rerr)
	}
	err = cluster.newOrchestratorList()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Could not set orchestrator list %s", err)
	}
	err = cluster.newReplicationPluginList()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Could not set replication plugin list %s", err)
	}
	// Proxies were just rebuilt with no knowledge of maintenance restored onto
	// Servers above (see newServerMonitor) -- replay the notification so
	// HAProxy/ProxySQL/MaxScale converge immediately instead of waiting on
	// their next refresh cycle.
	for _, server := range cluster.Servers {
		if server != nil && server.IsMaintenance {
			cluster.SetProxyServerMaintenance(server.ServerID)
		}
	}
	err = cluster.newAppList()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Could not set app list %s", err)
	}
	//fmt.Printf("INIT CLUSTER CONF :\n")
	//cluster.Conf.PrintConf()
	cluster.initScheduler()
	cluster.CheckDefaultUser(true)
	cluster.RefreshToolVersions()
	cluster.initResticLocalDir()
	cluster.StartResticManager()
	cluster.startBackupFolder() // the backups folder mount made now, not at the first mount check (#2091)
	// Config persistence is unlocked only now: the save queue is async and a
	// save executing mid-init captures a half-loaded config (missing external
	// users, restic paths, ACLs), emitting transient config change events
	// that then replay on peers.
	cluster.initConfigDone.Store(true)

	cluster.Conf.TopologyTarget = cluster.GetTopologyFromConf()
	cluster.addColumnstoreTag()
	cluster.addAnalyticTags()
	cluster.disableColumnstoreDynamic()
}

func (cluster *Cluster) initOrchetratorNodes() {
	if cluster.inInitNodes {
		return
	}
	cluster.inInitNodes = true

	//defer cluster.insideInitNodes = false
	//cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral,LvlInfo, "Loading nodes from orchestrator %s", cluster.Conf.ProvOrchestrator)
	if agents, err := cluster.serviceOrchestrator().Nodes(); !errors.Is(err, ErrOrchestratorNotSupported) {
		cluster.Agents, cluster.errorInitNodes = agents, err
	} else {
		// an unknown orchestrator (a block removed, a typo) loads without provisioning: never
		// a stop of the monitor (F2, ORCHESTRATOR_INTERFACE.md 3.4)
		cluster.errorInitNodes = fmt.Errorf("prov-orchestrator %s not supported", cluster.Conf.ConfiguredOrchestrator())
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "%s", cluster.errorInitNodes)
	}

	// Per-agent capacity (cpuCores/memBytes) is published through
	// agents.json, which the config push already stages for the BO. The old
	// SetAgentsCpuCoreMem min() into ImmuableFlagMap was write-only, flapped
	// at boot (empty agent list) and persisted 0 when agents had not
	// reported capacity — removed 2026-07-06.
	cluster.SetAgentsMaxCpuFreq()
	cluster.inInitNodes = false

}

func (cluster *Cluster) initScheduler() {
	if cluster.Conf.MonitorScheduler {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Initializing cluster scheduler")
		if cluster.scheduler != nil {
			cluster.scheduler.Stop()
		}
		cluster.scheduler = cron.New()
		cluster.SetSchedulerBackupLogical()
		cluster.SetSchedulerLogsTableRotate()
		cluster.SetSchedulerBackupPhysical()
		cluster.SetSchedulerBackupLogs()
		cluster.SetSchedulerOptimize()
		cluster.SetSchedulerAnalyze()
		cluster.SetSchedulerRollingRestart()
		cluster.SetSchedulerRollingReprov()
		cluster.SetSchedulerSlaRotate()
		cluster.SetSchedulerDbJobsSsh()
		cluster.SetSchedulerAlertDisable()
		cluster.SetSchedulerRotatePasswords()
		cluster.SetSchedulerMonitorSchema()
		cluster.SetSchedulerMonitorChecksum()
		cluster.SetSchedulerArchivePurge()
		if cluster.Status == ConstMonitorActif {
			cluster.scheduler.Start()
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Scheduler initialized but not started, monitor is in standby mode, will start on arbitration win, disable individual jobs as needed")
		}
	}

}

var pstates30 = []string{
	"WARN0084",             // Variables diff
	"ERR00090", "WARN0102", // Config related
	"WARN0093", "WARN0134", "WARN0145", // Restic related
	"WARN0101", "WARN0111", "WARN0112", // Backup related
	"WARN0141", "WARN0142", "WARN0143", "WARN0150", "WARN0151", // Tresholds
	"WARN0153",             // Job related
	"WARN0158",             // Job secrets mismatch
	"WARN0161", "WARN0162", // Service agents (CheckClusterServiceAgents runs %30)
	"WARN0169",             // On-premise SSH key (CheckOnPremiseSSHKey runs %30)
	"WARN0170",             // Configurator prerequisites (CheckConfiguratorPrerequisites runs %30)
	"WARN0190", "WARN0191", // Rejoin catalog (HasCatalogBackupForRejoin runs %30)
	"WARN0225", // Local backup storage over the BKU plan (RefreshBackupUnits runs %30)
	"WARN0247", // Logical dump client (CheckDumpClientCompatibility runs %30)
}

var pstates3600 = []string{
	"WARN0094",             // Restic
	"WARN0132", "WARN0137", // App templates
	"WARN0117", "WARN0118", "WARN0119", "WARN0120", "WARN0121", "WARN0156", "WARN0157", "WARN0167", // Tools versions
}

func (cluster *Cluster) Run() {
	defer cluster.LogPanicToFile("cluster")
	interval := time.Second

	// createKeys do nothing yet
	// the generated TLS set: created whole, or completed when a file is missing (a cluster added
	// before its servers stopped after the CA, #2360); CheckCertificates retries what is left
	if len(cluster.missingCertificateFiles()) > 0 {
		go cluster.completeCertificates()
	}

	cluster.Lock()
	cluster.Topology = config.TopoUnknown
	cluster.Unlock()
	cluster.MarkSecretVersionStoreDirty()

	for !cluster.exit.Load() {
		// The end of the licence never pauses the standby monitor (T34, #2529): arbitration stays
		// in force, the pair stays arbitrated.
		if !cluster.Conf.MonitorPause {
			// See reloadMu's declaration: serializes this tick's synchronous
			// work against a concurrent ReloadConfig() rebuild. Wrapped in a
			// func() purely so a panic anywhere in the tick still releases
			// the lock via defer -- the body itself is untouched.
			cluster.runTick(cluster.tickBody)
		}

		if cluster.clog != nil {
			clevel := config.ToLogrusLevel(cluster.Conf.LogGraphiteLevel)
			if cluster.clog.GetLevel() != clevel {
				cluster.clog.SetLevel(clevel)
			}
		}

		time.Sleep(interval * time.Duration(cluster.Conf.MonitoringTicker))

	}
}

// reloadDrainTimeout bounds how long ReloadConfig waits for tickWG to drain.
// See waitTickDrain and its call site in ReloadConfig for why this must not
// be indefinite.
const reloadDrainTimeout = 10 * time.Second

// waitTickDrain waits for tickWG to reach zero, up to timeout. Returns true
// if it drained fully, false if the timeout elapsed first. The Wait() runs in
// its own goroutine so a timeout can be observed without blocking the
// caller; if tickWG never drains, that goroutine leaks for the life of the
// process, which is an accepted tradeoff for a codepath that should be rare
// (see ReloadConfig's caller).
func (cluster *Cluster) waitTickDrain(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		cluster.tickWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// trackTickGoroutine launches fn in a goroutine tracked by tickWG. Use it for
// a tick's genuinely fire-and-forget spawns -- ones not already joined by a
// local sync.WaitGroup within the same tick (e.g. the wg/goRun-based Phase
// 1/2/3 work already is). See tickWG's declaration for why this matters for
// reload safety.
func (cluster *Cluster) trackTickGoroutine(fn func()) {
	cluster.tickWG.Add(1)
	go func() {
		defer cluster.tickWG.Done()
		fn()
	}()
}

// runTick runs one monitoring tick under reloadMu. A panic ends this tick, never the cluster's
// monitoring: the deferred recover of Run ended the loop, and the cluster stayed unmonitored
// without a sign (F2).
func (cluster *Cluster) runTick(tick func()) {
	cluster.reloadMu.Lock()
	defer cluster.reloadMu.Unlock()
	defer cluster.recoverTickPanic()
	tick()
}

// tickPanicHold is how long ERR00145 stays open after a tick stopped on a panic.
const tickPanicHold = 10 * time.Minute

// recoverTickPanic recovers a panic of one monitoring tick: logged at ERROR with its stack, kept in
// panic.log as before, and ERR00145 raised for tickPanicHold; the loop goes on with the next tick.
func (cluster *Cluster) recoverTickPanic() {
	r := recover()
	if r == nil {
		return
	}
	what := fmt.Sprint(r)
	now := time.Now()
	seen := &tickPanicSeen{at: now, what: what, first: now, count: 1}
	if p := cluster.tickPanic.Load(); p != nil && p.what == what && now.Sub(p.first) < tickPanicHold {
		// the same panic again within the hold: counted, its stack not logged again (F4)
		seen.first, seen.count = p.first, p.count+1
		cluster.tickPanic.Store(seen)
		return
	}
	stack := string(debug.Stack())
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Monitoring tick stopped on a panic: %v\n%s", r, stack)
	if cluster.Conf.WorkingDir != "" {
		content, _ := json.MarshalIndent(map[string]any{"cluster": cluster.Name, "task": "tick", "panic": what, "stacktrace": stack}, "", "\t")
		_ = os.WriteFile(filepath.Join(cluster.Conf.WorkingDir, cluster.Name, "panic.log"), content, 0644)
	}
	cluster.tickPanic.Store(seen)
}

// tickPanicSeen is the last tick panic: when, what, and how many times the same panic came since
// its stack was logged (first).
type tickPanicSeen struct {
	at    time.Time
	what  string
	first time.Time
	count int
}

// raiseTickPanicState keeps ERR00145 open for tickPanicHold after a tick stopped on a panic.
func (cluster *Cluster) raiseTickPanicState() {
	p := cluster.tickPanic.Load()
	if p == nil || time.Since(p.at) > tickPanicHold || cluster.StateMachine == nil {
		return
	}
	cluster.SetState("ERR00145", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(clusterError["ERR00145"], cluster.Name, p.at.UTC().Format(time.RFC3339), p.count, p.what), ErrFrom: "MON"})
}

// tickBody is Run()'s per-iteration monitoring work, extracted only so
// reloadMu can wrap it with a plain defer (see Run()) without reformatting
// the ~225-line body itself.
func (cluster *Cluster) tickBody() {
	cluster.raiseTickPanicState()
	cluster.ServerIdList = cluster.GetDBServerIdList()
	cluster.ProxyIdList = cluster.GetProxyServerIdList()
	cluster.AppIdList = cluster.GetAppServerIdList()
	if cluster.ResticManager != nil {
		cluster.IsResticQueuePaused = cluster.ResticManager.IsPaused()
	}
	if cluster.ServerGlobals != nil && cluster.ServerGlobals.BackupSemaphore != nil {
		cluster.BackupSlotsInUse = len(cluster.ServerGlobals.BackupSemaphore)
		cluster.BackupSlotsTotal = cap(cluster.ServerGlobals.BackupSemaphore)
	}
	cluster.BackupsInProgress = cluster.snapshotBackupProgress()
	cluster.trackTickGoroutine(func() { cluster.CheckDefaultUser(false) })

	if cluster.HasBadConfigMeasurement() {
		cluster.SetState("WARN0135", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0135"], cluster.ErrorConfigs), ErrFrom: "CONFIG"})
	}

	select {
	case sig := <-cluster.switchoverChan:
		if sig {
			if cluster.Status == "A" {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Signaling Switchover...")
				cluster.MasterFailover(false)
				cluster.switchoverCond.Send <- true
			} else {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Not in active mode, cancel switchover %s", cluster.Status)
			}
		}

	default:
		if cluster.Conf.LogLevel > 2 {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Monitoring server loop")
			if len(cluster.Servers) > 0 {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Servers not nil : %v\n", cluster.Servers)
				for k, v := range cluster.Servers {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Servers loops k : %d, url : %s, state : %s, prevstate %s", k, v.URL, v.State, v.PrevState)
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Server [%d]: URL: %-15s State: %6s PrevState: %6s", k, v.URL, v.State, v.PrevState)
				}
				if m := cluster.GetMaster(); m != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Master [ ]: URL: %-15s State: %6s PrevState: %6s", m.URL, m.State, m.PrevState)
					for k, v := range cluster.slaves {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Slave  [%d]: URL: %-15s State: %6s PrevState: %6s", k, v.URL, v.State, v.PrevState)
					}
				}
			}
		}
		// Phase 1: topology discovery must complete before anything reads Servers
		wg := new(sync.WaitGroup)
		wg.Add(1)
		go cluster.TopologyDiscover(wg)
		wg.Wait()

		cluster.CheckInterventionSchedule()
		// a stop's hold on the failover, kept before the failure check below (cluster_services_stop.go)
		cluster.checkServicesHold()

		if cluster.runOnceAfterTopology {
			if cluster.Conf.BackupEncryption {
				// Once per process: removes encryption staging left by a crash
				// or kill at startup, before any encrypted backup job runs.
				cluster.trackTickGoroutine(cluster.cleanupStaleEncryptionArtifacts)
			}
			if !cluster.IsInFailover() {
				if cluster.IsActive() {
					cluster.proxysqlBootstrapDue.Store(false) // the ProxySQL bootstrap runs here
				}
				cluster.initProxies()
			}
			cluster.trackTickGoroutine(cluster.initOrchetratorNodes)
			cluster.trackTickGoroutine(cluster.ResticFetchRepo)
			cluster.SetRollingJobsUpgradeState()
			cluster.CleanupRestartCookies()
			cluster.ReloadLogPlugins()
			if master := cluster.GetMaster(); master != nil {
				// The dictionary restored from dicttables.json gives the totals at once, but it
				// is only the last scan before the restart: tables dropped or created since are
				// not in it, and the per-server table lists are empty until a scan. The scan
				// runs once here, cache or not (it used to be skipped when a cache existed,
				// leaving both stale until the scheduler's cron, 02:17 by default, #1843).
				cachedTables := master.DictTables.ToNewMap()
				if len(cachedTables) > 0 {
					var tottablesize, totindexsize int64
					for _, t := range cachedTables {
						tottablesize += t.DataLength
						totindexsize += t.IndexLength
					}
					cluster.WorkLoad.DBTableSize = tottablesize
					cluster.WorkLoad.DBIndexSize = totindexsize
				}
				cluster.trackTickGoroutine(cluster.MonitorSchema)
			}
			cluster.runOnceAfterTopology = false
		} else {

			if !cluster.IsInFailover() {
				// The cluster became Active since the last pass (the arbitration's decision at start, a
				// later promotion): the ProxySQL bootstrap, which a standby never runs, runs now, before
				// the proxies' refresh (#2544).
				if cluster.IsActive() && cluster.proxysqlBootstrapDue.CompareAndSwap(true, false) {
					cluster.initProxySQL()
				}
				goRun := func(fn func()) {
					wg.Add(1)
					go func() {
						defer wg.Done()
						fn()
					}()
				}
				heartbeats := cluster.StateMachine.GetHeartbeats()

				// Fire-and-forget: long-running, no synchronization needed
				if cluster.Conf.MdbsProxyOn {
					cluster.trackTickGoroutine(cluster.MonitorSchema)
				}
				if heartbeats%30 == 0 {
					cluster.trackTickGoroutine(cluster.CheckBackupServerDumpClient)
					cluster.trackTickGoroutine(cluster.initOrchetratorNodes)
					cluster.trackTickGoroutine(cluster.CheckCredentialRotation)
				}
				if heartbeats%3600 == 0 {
					cluster.trackTickGoroutine(cluster.RefreshAllAppTemplateMD5)
				}
				if cluster.Conf.BackupReconcileInterval > 0 && heartbeats%int64(cluster.Conf.BackupReconcileInterval) == 0 {
					cluster.ReconcileSnapshotMetadataAsync()
				}

				// Phase 2: parallel reads of stable topology — Phase 3 depends on these
				goRun(cluster.ArbitratorHandler)
				wg.Add(1)
				go cluster.refreshProxies(wg)
				// The apps' checks are not waited for: topology discovery and failover
				// detection never wait on an app. Each is bounded by its deadline
				// (monitor_subscription.go) and publishes its findings when it ends.
				cluster.startAppChecks()
				if heartbeats%10 == 0 {
					goRun(cluster.MonitorTableSchemaDiff)
					cluster.trackTickGoroutine(cluster.ScrapeComputeSensors) // APU sensor: om3 per-service cgroup metrics of the apps + proxies (cluster_compute_sensor.go); HTTP to the agents, never waited by the tick
				}
				if heartbeats%30 == 0 {
					goRun(cluster.ResticFetchRepo)
					goRun(cluster.MonitorVariablesDiff)
					goRun(cluster.MonitorVariablesChange)
					goRun(cluster.RefreshBackupUnits) // BKU: local backup disk vs prov-db-bku (WARN0225, preserved via pstates30) + BAU: remote restic archive, no plan
				}
				wg.Wait()
				// The master the minority fail-safe detached in Phase 2 is dropped here, once
				// Phase 2's readers are done and before Phase 3's start (cluster_split.go).
				cluster.applyMinorityMasterDrop()

				// Phase 3: parallel — depends on Phase 2, independent of each other
				if heartbeats%30 == 0 {
					goRun(cluster.MonitorQueryRules)
				}
				if heartbeats%60 == 0 {
					goRun(cluster.RefreshBackupMount) // the backups folder mount (#2091), never blocks
				}
				if cluster.Conf.TestInjectTraffic || cluster.Conf.TestInjectTrafficStaging || cluster.Conf.AutorejoinSlavePositionalHeartbeat || cluster.Conf.MonitorWriteHeartbeat {
					// Background and non-reentrant (Stéphane 2026-10-05): the tick never waits
					// for the marker, and a marker still stuck from an earlier tick is not
					// doubled -- see cluster_inject_traffic.go.
					cluster.startInjectProxiesTraffic()
				} else {
					cluster.stopInjectProxiesTraffic()
				}
				if heartbeats%3600 == 0 {
					goRun(cluster.PurgeExpiredDirectReseedSystemArtifacts)
					goRun(cluster.RefreshToolVersions)
					goRun(cluster.CheckBackupToolVersions)
					goRun(cluster.CheckComplianceUpdate)
					goRun(cluster.ReloadDockerRepos)
				}
				goRun(cluster.CheckWaitRunJobSSH)
				goRun(cluster.CheckDummyConfigSendCookies)
				goRun(cluster.CheckRestartContainerCookies)
				goRun(cluster.PrintDelayStat)
				if cluster.SlavesOldestMasterFile.Suffix == 0 {
					goRun(cluster.CheckSlavesReplicationsPurge)
				}
				if heartbeats%10 == 0 {
					goRun(cluster.CheckJobsVersion)
				}
				if heartbeats%30 == 0 {
					goRun(func() { cluster.IsValidBackup = cluster.HasValidBackup() })
					goRun(func() { cluster.HasCatalogBackupForRejoin() })
					// off the tick: it waits for backupMetaMutex and reads backup files (#2023)
					cluster.trackTickGoroutine(cluster.refreshBackupProofs)
					// off the tick: it stats or walks the registered discovered backups (#2073)
					cluster.trackTickGoroutine(cluster.checkRegisteredBackups)
					goRun(cluster.CheckCanSaveDynamicConfig)
					goRun(cluster.CheckIsOverwrite)
					goRun(cluster.CheckAllBackupEstimatedSize)
					goRun(cluster.CheckOpenSVCTresholds)
					goRun(cluster.JobsCheckSchedulerTable)
					goRun(cluster.CheckOnPremiseSSHKey)
					goRun(cluster.CheckOnPremiseSSHConnect)
					goRun(cluster.CheckConfiguratorPrerequisites)
					goRun(cluster.CheckGlobalDeprecatedKeys)
					goRun(cluster.CheckClusterDeprecatedKeys)
					goRun(cluster.CheckJobsExecRemoteIgnored)
					goRun(cluster.CheckClusterServiceAgents)
				}
				if cluster.Conf.GraphiteMetrics && heartbeats%5 == 0 {
					cluster.CollectComputeMetrics()    // queue APU (proxies+apps) BEFORE the flush -> same batch
					cluster.CollectBackupUnitMetrics() // queue BKU (plan, local) + BAU (remote archive) into the same batch
					cluster.CollectPerAgentMetrics()   // queue per-agent DBU+APU rollup into the same batch
					goRun(func() { cluster.SendGraphiteMetrics() })
					goRun(cluster.CheckDisksUsage)
				}
				cluster.CheckReseedReadiness() // WARN0222/0223/0224 gate the rolling reprov across a major
				wg.Wait()

				// PreserveState for non-running ticks (fast, no I/O)
				if heartbeats%10 != 0 {
					cluster.StateMachine.PreserveState("WARN0147")
					cluster.SchemaStateMachine.PreserveState("WARN0164")
				}
				if heartbeats%30 != 0 {
					cluster.StateMachine.PreserveState(pstates30...)
					cluster.ConfigStateMachine.PreserveState("WARN0159", "WARN0160", "WARN0178", "WARN0279")
				}
				if heartbeats%60 != 0 {
					cluster.ConfigStateMachine.PreserveState("WARN0369") // the engines bundle, checked with the plugins (%60)
				}
				cluster.CheckOrchestratorResolved() // ERR00148 while prov-orchestrator names nothing known
				cluster.CheckSecretsWithheld()      // ERR00151 while a saved file left a secret out (no key)
				cluster.CheckOrchestratorFailures() // ERR00149 while an orchestrator action failed and has not succeeded since
				cluster.CheckProvScriptFailures()   // ERR00153 / WARN0393 while a pre or post script failed and has not succeeded since
				cluster.checkProvisionStopped()     // WARN0391 while the last full provisioning stopped before its end
				cluster.checkTagRefusals()          // WARN0382 while a tag refusal stands
				cluster.checkVolumeResizeRefusals() // WARN0384 while a volume grow refusal stands
				if heartbeats%3600 != 0 {
					cluster.StateMachine.PreserveState(pstates3600...)
					cluster.ConfigStateMachine.PreserveState("WARN0168")
				}
				if !(cluster.Conf.GraphiteMetrics && heartbeats%5 == 0) {
					cluster.StateMachine.PreserveState("WARN0139", "WARN0140")
				}
				// Preserved only while GraphiteMetrics stays enabled: bundling this
				// with WARN0139/WARN0140 above would make the outer condition true on
				// every tick once GraphiteMetrics is turned off (SendGraphiteMetrics
				// never runs to naturally resolve it), self-sustaining WARN0192
				// forever via PreserveState re-adding it from OldState each tick.
				if cluster.Conf.GraphiteMetrics && heartbeats%5 != 0 {
					cluster.StateMachine.PreserveState("WARN0192")
				}
				cluster.checkBenchmarkState()
				if !cluster.CanInitNodes {
					cluster.SetState("ERR00082", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00082"], cluster.errorInitNodes), ErrFrom: "OPENSVC"})
				}
				if !cluster.CanConnectVault {
					cluster.SetState("ERR00089", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00089"], cluster.errorConnectVault), ErrFrom: "OPENSVC"})
				}
				// APPERR007: an app's check stuck in flight well past its deadline (each
				// app's own check counts its failure, CheckLate; this is the pipeline view).
				// Stale has no meaning any more: an app is checked on its interval.
				cluster.Lock()
				appCount := len(cluster.Apps)
				lastStart := cluster.AppRefreshLastStart
				lastEnd := cluster.AppRefreshLastEnd
				lastDurationMs := cluster.AppRefreshLastDurationMs
				cluster.Unlock()
				if appCount > 0 {
					threshold := appRefreshStaleThreshold(cluster.Conf.MonitoringTicker, appCount, appCount, cluster.Conf.Timeout, lastDurationMs)
					_, stuck := appRefreshStaleness(!lastStart.IsZero(), lastStart, lastEnd, time.Now(), threshold)
					if stuck {
						cluster.SetState("APPERR007", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["APPERR007"], cluster.Name, threshold, lastEnd.Format(time.RFC3339)), ErrFrom: "APP"})
					}
				}
			} else {
				cluster.StateMachine.PreserveState("ERR00100")
			}
		}

		cluster.EmitAppErrors()
		cluster.refreshMonitoredApps()

		// ERR00092 is ERROR, as discovery raises it: the cluster does not run the topology it is
		// declared with, and stays so until the operator bootstraps replication, rejoins a server
		// or changes the target (one code, one severity)
		if cluster.HasDiscoverTopologyMismatchTarget() {
			cluster.SetState("ERR00092", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(clusterError["ERR00092"], cluster.Name, cluster.Topology, cluster.Conf.TopologyTarget), ErrFrom: "TOPO"})
		}

		// AddChildServers can't be done before TopologyDiscover. The child servers it adds are ignored here: they take no part in this cluster's election (electFailoverCandidate)
		err := cluster.AddChildServers()

		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Fail of AddChildServers %s", err)
		}
		// the master's replicas in other clusters, found as the child clusters are (#2473)
		cluster.refreshExternalReplicas()

		cluster.IsFailable = cluster.GetStatus()
		cluster.IsMasterDown = cluster.GetMaster() == nil || cluster.GetMaster().IsFailed()
		cluster.CheckDBCredentials()
		cluster.CheckGaleraSSTAccount()
		// a Galera split (nodes in different clusters) is reported every tick, not only when
		// a failover is evaluated: CheckFailed returns early without a master (#2191)
		cluster.IsSameWsrepUUID()
		cluster.CheckReplicationTLS()
		// the generated TLS set: WARN0318 while a file is missing, completed in the background
		cluster.CheckCertificates()
		cluster.CheckSecretLoginLegacy()
		cluster.CheckJobStreamRefused()
		cluster.CheckJobLoginRefused()
		cluster.CheckJobsSilent(time.Now())
		cluster.CheckJobsCli()
		// the credential store entries: full passes, stores behind, queue drops (#2227)
		cluster.CheckSecretKvStores()
		// a skipped scheduled password rotation (#2269)
		cluster.CheckScheduledPasswordRotation()
		// the client apps of a Cloud18 instance run without the sandbox runtime
		cluster.CheckAppSandboxRuntime()
		// the apps the instance admin trusts run without the sandbox runtime
		cluster.CheckAppDockerTrusted()
		// the host step of the rolling upgrade without effect: no host backend, servers without a VM
		cluster.CheckRollingUpgradeHost()
		// Replication plugins: supervised on the active monitor only (#2015). Before CheckLogPlugins:
		// the workload states they raise (WARN0353, WARN0375, WARN0378, WARN0385, WARN0386, WARN0387, WARN0388) are in the
		// workload machine when CheckLogPlugins copies it into WorkloadStates for the API; run after
		// it, they were cleared at the end of the tick without ever being shown
		cluster.CheckReplicationPlugins()
		// Run generic log-tailer plugin checks (errorlog / sqlerrorlog / slowlog 24h)
		cluster.CheckLogPlugins()
		// CheckFailed trigger failover code if passing all false positiv and constraints
		cluster.CheckFailed()
		// Run any operator-armed rejoin (GUI delta viewer) — independent of
		// Conf.Autorejoin and the Failed->up edge, so a manual rejoin actually
		// executes even with auto-rejoin off.
		cluster.ProcessArmedRejoins()
		cluster.IsConfigPathChange = cluster.HasConfigPathChanged()
		cluster.SetStatus()
		cluster.CheckBackupStates()
		cluster.CheckResticErrors()
		cluster.CheckPluginRejectionStates()
		cluster.StateProcessing()
		cluster.CheckHasFailCertLoadP12()
		cluster.CheckK8SResourceSensor()
		cluster.trackTickGoroutine(cluster.GetSlowLogTable) // prevent blocking cycle
	}
}

func (cluster *Cluster) StateProcessing() {
	// Materialize the DB plan when the admin hasn't set it (prov-service-plan-dbu == 0, the
	// default) OR on an on-premise/local orchestrator (no marketplace contract sets it there):
	// compute it = max(prov-db-* in DBU) × node count (per-node DBU × DB nodes) and SET it.
	// prov-service-plan-dbu is then a REAL, always-populated config field that propagates to
	// every serialization -- the GUI just READS it, never re-derives ratios in JS.
	if len(cluster.Servers) > 0 {
		// prov-service-plan-dbu is the CLIENT-SET technical resource RESERVATION (the
		// contract the slider moves) -- it is NOT derived from the provisioned resource
		// (prov-db-*), which lives UNDER the cap. Only auto-seed it when unset (0) or on
		// on-premise (no marketplace sets it there); a client-set value is left alone so a
		// reservation can legitimately sit above what is currently provisioned.
		orch := cluster.GetOrchestrator()
		onPremise := orch == config.ConstOrchestratorOnPremise || orch == config.ConstOrchestratorLocalhost || orch == ""
		if cluster.Conf.ProvServicePlanDbu == 0 || onPremise {
			cluster.Conf.ProvServicePlanDbu = cluster.GetProvDbuFromConfigPerNode() * len(cluster.Servers)
		}
	}
	if !cluster.StateMachine.IsInFailover() {
		// trigger action on resolving states
		cstates := cluster.StateMachine.GetResolvedStates()
		for _, s := range cstates {
			//Remove from captured state if already resolved, so it will capture next occurence
			cluster.GetStateMachine().CapturedState.Delete(s.ErrKey)
			servertoreseed := cluster.GetServerFromURL(s.ServerUrl)

			if s.ErrKey == "WARN0073" || s.ErrKey == "WARN0175" {
				cluster.releaseBackupSlot()
			}
			// WARN0074/WARN0076 resolved: the jobs script picked the physical reseed/flashback up.
			// Its backup is streamed from when it was queued (dispatchPhysicalJob); this edge is
			// a second chance only, a no-op once dispatched: a task picked up before any tick saw
			// it waiting never opens the state, so the edge alone left it without a stream.
			if s.ErrKey == "WARN0074" && servertoreseed != nil {
				cluster.dispatchPhysicalJob(servertoreseed, "reseed"+cluster.Conf.BackupPhysicalType, false)
			}

			// WARN0075 (logical reseed) is handled below, off the GetOpenStates()
			// loop rather than this resolved-edge -- see the comment there for why.
			if s.ErrKey == "WARN0076" && servertoreseed != nil {
				cluster.dispatchPhysicalJob(servertoreseed, "flashback"+cluster.Conf.BackupPhysicalType, true)
			}

			if s.ErrKey == "WARN0111" {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Cluster have logical backup")
				for _, srv := range cluster.Servers {
					if srv.HasWaitLogicalBackupCookie() {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Server %s was waiting for logical backup", srv.URL)
						cluster.trackTickGoroutine(func() {
							err := srv.JobReseedLogicalBackup(context.Background(), "default")
							if err != nil {
								cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Logical reseed on %s error: %s", srv.URL, err.Error())
							}
						})
					}
				}
			}
			if s.ErrKey == "WARN0112" {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Cluster have physical backup")
				for _, srv := range cluster.Servers {
					if srv.HasWaitXtrabackupCookie() || srv.HasWaitMariabackupCookie() {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Server %s was waiting for physical backup", srv.URL)
						cluster.trackTickGoroutine(func() {
							err := srv.JobReseedPhysicalBackup("default")
							if err != nil {
								cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, err.Error())
							}
						})
					}
				}
			}
			if s.ErrKey == "WARN0148" && servertoreseed != nil {
				cluster.trackTickGoroutine(func() { servertoreseed.UpgradeJobsScript() })
			}

			if s.ErrKey == "WARN0155" {
				cluster.trackTickGoroutine(func() { cluster.RollingJobsUpgrade() })
			}

			if s.ErrKey == "WARN0163" {
				cluster.trackTickGoroutine(cluster.MonitorSchema)
			}

			//		cluster.statecloseChan <- s
			cluster.CheckAlert(s, true)
			cluster.BashScriptCloseSate(s)
		}

		//Replace old state print
		cluster.LogPrintAllStates()
		cluster.LogPrintAllWorkloadStates()
		cluster.LogPrintAllSecurityStates()
		cluster.LogPrintAllSchemaStates()

		// trigger action on resolving states
		ostates := cluster.StateMachine.GetOpenStates()
		for _, s := range ostates {
			cluster.CheckCapture(s)

			// WARN0075 (logical reseed) is launched off the open state itself,
			// checked every tick, rather than an open/resolved edge. An edge-based
			// trigger split by job-tracking mode (DB-backed resolved edge vs
			// memory-tracked open edge) is fragile: MonitorScheduler and
			// SchedulerJobsMode are live-reloadable (see
			// Cluster.SwitchMonitoringScheduler), and if either changes between
			// the tick WARN0075 opens and the tick it would resolve, the two
			// edges stop being mutually exclusive -- either both fire (relaunching
			// a finished reseed, clobbering its result) or neither does (the
			// original deadlock, just reintroduced via a mode flip instead of a
			// static config). Checking the open state every tick removes the
			// dependency on that agreement entirely: launchLogicalReseed is
			// idempotent (HasReseedingState + an atomic dispatch flag), so
			// calling it repeatedly while WARN0075 stays open is a safe no-op
			// once the real attempt is in flight or done. WARN0074/WARN0076
			// (physical reseed/flashback) are dispatched when their task is
			// queued, once per reseed (dispatchPhysicalJob), their resolved
			// edge being a second chance only: with the jobs script in a
			// container (OpenSVC, K8s) they run with the scheduler off too.
			if s.ErrKey == "WARN0075" {
				if server := cluster.GetServerFromURL(s.ServerUrl); server != nil {
					cluster.launchLogicalReseed(server)
				}
			}
		}

		for _, s := range cluster.StateMachine.GetLastOpenedStates() {
			if s.ErrKey == "WARN0166" {
				server := cluster.GetServerFromURL(s.ServerUrl)
				if server == nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlWarn,
						"Restic reseed queued but server not found: %s", s.ServerUrl)
				} else {
					req, ok := server.DequeueResticReseed()
					if !ok {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlWarn,
							"Restic reseed queued but no pending request for %s", server.URL)
						continue
					}
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlInfo,
						"Dequeued restic reseed request for %s snapshot=%s method=%s strategy=%s",
						server.URL, req.SnapshotID, req.Method, req.Strategy)
					srv, request := server, req
					cluster.trackTickGoroutine(func() {
						err := srv.JobReseedFromRestic(request.SnapshotID, request.Method, request.Strategy, request.Options)
						if err != nil {
							if srv.HasAnyReseedingState() {
								srv.SetInReseedBackup("")
							}
							if srv.HasWaitResticReseedCookie() {
								if err := srv.DelWaitResticReseedCookie(); err != nil {
									cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlWarn,
										"Failed to clear restic reseed cookie after error for %s snapshot=%s: %s", srv.URL, request.SnapshotID, err)
								}
							}
							cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlErr,
								"Restic reseed failed for %s snapshot=%s: %s", srv.URL, request.SnapshotID, err)
							return
						}
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlInfo,
							"Restic reseed completed for %s snapshot=%s", srv.URL, request.SnapshotID)
					})
				}
			}

			cluster.CheckAlert(s, false)
			cluster.BashScriptOpenSate(s)

		}

		cluster.StateMachine.ClearState()
		cluster.WorkloadStateMachine.ClearState()
		cluster.SecurityStateMachine.ClearState()
		cluster.SchemaStateMachine.ClearState()
		cluster.ConfigStateMachine.ClearState()
		// Periodic config save is no longer driven from the cluster monitor loop.
		// The server-level loop fans out per-cluster saves (server.go serve loop);
		// see doc/implementation/config/CONFIG_SYNC.md decision #3. Event-driven
		// saves (API setters, failover, etc.) still call SaveConfig directly.
	}

	cluster.CheckSendMail()
	cluster.CheckAlertChannels()
}

// dispatchPhysicalJob streams the backup of a physical reseed or flashback, once per reseed, off
// the monitor loop: WaitAndSendSST waits until the jobs script listens (its task waiting, state
// 2), so it starts as soon as the task is queued. Called at the queuing and again on the
// WARN0074/WARN0076 resolved edge; the second call is a no-op. A second stream would wait for a
// receiver already served and fail the job after sst-wait-max-loop.
func (cluster *Cluster) dispatchPhysicalJob(server *ServerMonitor, task string, flashback bool) {
	if !server.HasReseedingState(task) {
		return
	}
	if !server.physicalJobDispatched.CompareAndSwap(false, true) {
		return
	}
	cluster.trackTickGoroutine(func() {
		process, what := server.ProcessReseedPhysical, "reseed"
		if flashback {
			process, what = server.ProcessFlashbackPhysical, "flashback"
		}
		err := process(task)
		if err == nil {
			// NOTE: a rejoin-armed reseed is NOT reconciled here — ProcessReseedPhysical only
			// arms a detached WaitAndSendSST/SSTRunSender goroutine and returns nil, so err is
			// not the real outcome. Reconciliation happens at true completion (IsReseeding
			// clear) via reconcileDeferredRejoinReseeds.
			return
		}
		// errServerNotReseeding means the reseed flag was already clear when the job was
		// entered -- most commonly because a terminal-job reconciliation already ran
		// AfterJobProcess for this task on a job that finished successfully. Marking a
		// finished job Halted would relabel a success as a failure in the runtime cache, so
		// skip the state write for that case only; any other error is a genuine failure and
		// still gets halted.
		if !errors.Is(err, errServerNotReseeding) {
			server.JobsUpdateState(task, err.Error(), JobStateHalted, 1)
		}
		if server.HasReseedingState(task) {
			server.SetInReseedBackup("")
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Fail of processing %s for %s: %s", what, server.URL, err)
		if !flashback {
			server.MarkReseedFailed(err)
		}
	})
}

// reseedDispatchHook is called by launchLogicalReseed between the check of the publication gate and the claim
// of the dispatch. It exists for the tests that run a cancel and a request in that interval; it is nil in production.
var reseedDispatchHook func(server *ServerMonitor, task string)

// launchLogicalReseed starts the async logical reseed for a server that has
// WARN0075 open, if it isn't already running one. Two guards make repeated
// calls (StateProcessing checks every open WARN0075 on every tick, see the
// GetOpenStates() loop above) safe no-ops instead of duplicate/relaunched
// attempts:
//   - HasReseedingState(task): ProcessReseedLogical only ever runs for a
//     server actually armed (TrySetInReseedBackup, done at request time) for
//     this exact task, and its deferred cleanup (srv_job_backup.go, top of
//     ProcessReseedLogical) clears that flag on both success and failure. So
//     once a reseed finishes, this becomes false and later calls -- e.g. from
//     a stale trigger -- correctly do nothing instead of relaunching a
//     finished reseed and clobbering its result.
//   - logicalReseedDispatching (atomic, CompareAndSwap): closes the window
//     HasReseedingState alone can't, since it stays true for the entire
//     in-flight duration -- without this, two calls arriving while the first
//     is still running (e.g. two ticks in a row seeing the same open state)
//     could both enter ProcessReseedLogical concurrently against the same
//     server, which is a correctness/data-safety issue, not just a
//     bookkeeping one.
func (cluster *Cluster) launchLogicalReseed(servertoreseed *ServerMonitor) {
	// The task is the one the server was armed with at request time
	// (TrySetInReseedBackup), never guessed from backup-logical-type: a reseed may
	// restore a backup of the other logical tool (a discovered backup, a parent's),
	// and a server that ran a reseed with the configured tool before keeps that job
	// result, so a guess named the wrong task and the reseed never started (#2365).
	_, task := servertoreseed.GetReseedingState()
	switch config.TaskName(task) {
	case config.ConstTaskReseedDump, config.ConstTaskReseedMydumper:
	default:
		// WARN0075 open without a logical reseed armed: a finished reseed's stale
		// trigger, or a server armed for another task. Logged so a reseed that never
		// starts shows why.
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlDbg, "Logical reseed of %s not launched: the server is armed for %q, not a logical reseed", servertoreseed.URL, task)
		return
	}
	if servertoreseed.reseedIsPublishing() {
		// the request that armed the server is still storing its job: the task entry is not its own yet.
		// WARN0075 is opened again at the next tick, when it is.
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlDbg, "Logical reseed of %s not launched: the request that armed %q has not stored its job yet", servertoreseed.URL, task)
		return
	}
	// test seam: nil in production. The dispatcher has read the armed task and passed the publication gate, and
	// has not claimed the dispatch yet.
	if hook := reseedDispatchHook; hook != nil {
		hook(servertoreseed, task)
	}
	if !servertoreseed.logicalReseedDispatching.CompareAndSwap(false, true) {
		return
	}

	srvReseed := servertoreseed
	reseedTask := task
	cluster.trackTickGoroutine(func() {
		defer srvReseed.logicalReseedDispatching.Store(false)
		gen, err := srvReseed.processReseedLogical(reseedTask)
		if errors.Is(err, errReseedNotPublished) {
			// the job read nothing and did nothing: it is no failure of the entry, the replica or the reservation, which
			// are the request's. The next tick launches the job once the request has stored it.
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlDbg, "Logical reseed of %s not started: the request that armed %q has not stored its job yet", srvReseed.URL, reseedTask)
			return
		}
		// What the job's end writes (the entry, the armed state, the failure mark, the jobs-table row) is the job's
		// while its reservation is the current one. A cancel can release it while the job runs and a request reserve
		// the task again: those are then that request's, and nothing of them is touched.
		owned := srvReseed.whileOwningReservation(gen, reseedTask, "end of job", func() {
			// the jobs-table row the reseed's prepare inserted (SQL jobs mode) is closed
			// with this outcome: nothing else closes it (closeLogicalReseedJobRow)
			defer srvReseed.closeLogicalReseedJobRow(reseedTask, err)
			if err != nil {
				srvReseed.JobsUpdateStateRuntimeOnly(reseedTask, err.Error(), JobStateErrorExec, 1)
				srvReseed.releaseReseedOf(gen)
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Fail of processing logical reseed for %s: %s", srvReseed.URL, err)
				srvReseed.MarkReseedFailed(err)
			}
		})
		if !owned {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Logical reseed job of %s ended after its reservation was released and the replica armed again (a new reservation, or a state armed by name); the entry, the armed state and the failure mark of the new owner are left as they are (job result: %v)", srvReseed.URL, err)
		}
		// Rejoin-armed reseed outcome is reconciled uniformly at true
		// completion (IsReseeding clear) by reconcileDeferredRejoinReseeds,
		// not here — see that function and the WARN0074 note above.
	})
}

func (cluster *Cluster) Stop() {
	cluster.stopOnce.Do(func() {
		// Instrumented shutdown: time every phase so a slow stop pinpoints itself
		// in the log (e.g. "Stop[curepipe] resticUnmount took 8s") instead of
		// leaving us guessing where the seconds go. Clusters stop concurrently, so
		// the overall stop time is the slowest cluster's slowest phase.
		stopStart := time.Now()
		phase := func(name string, fn func()) {
			t := time.Now()
			fn()
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Stop[%s] %s took %s", cluster.Name, name, time.Since(t))
		}

		cluster.exit.Store(true)
		// the monitor loop that gives them back when the backup states resolve ends here
		cluster.releaseBackupSlots()

		phase("replicationPlugins", cluster.StopReplicationPlugins)
		// the goroutines each server and proxy monitor runs (log tailers and watchers,
		// internal proxy): a deleted cluster left them running forever (T18)
		phase("monitors", cluster.releaseMonitors)
		phase("scheduler", func() {
			if cluster.scheduler != nil {
				cluster.scheduler.Stop()
			}
		})
		phase("templateMD5Worker", func() {
			cluster.CloseRefreshTemplateMD5Worker()
		})
		phase("backupFolderUnmount", cluster.UnmountBackupFolder)
		if cluster.ResticManager != nil {
			phase("resticUnmount", func() {
				// Shutdown uses ForceUnmountRepo (lazy detach, no 5-min wait for
				// active mount users) — UnmountRepo's user-wait was the 40-68s stall.
				if err := cluster.ResticManager.ForceUnmountRepo(); err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlWarn, "Restic force unmount on shutdown failed: %s", err)
				}
			})
			phase("resticWorkerShutdown", func() {
				cluster.ResticManager.ShutdownWorker()
			})
		}
		phase("saveConfig", func() {
			cluster.ConfigManager.SaveConfig(cluster, true)
		})
		// last: the phases above may still alert
		phase("alertChannels", cluster.stopAlertChannels)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Stop[%s] done, total %s", cluster.Name, time.Since(stopStart))
	})
}

func (cluster *Cluster) SetIsSavingConfig(val bool) {
	cluster.IsSavingConfig = val
}

// SecurityScore holds the compliance status for each security check.
// Each field maps to a tag that can be contributed by an external plugin
// via ScoreCheck.Tag. Score (0-100) is the percentage of passing checks.
//
// When multiple servers in a cluster report the same tag (e.g. HasAuditPlugins),
// the cluster-level result is the AND of all per-server results: every server
// must pass for the check to count as passing. This prevents a replica that
// has a feature from masking a master that does not.
type SecurityScore struct {
	HasSSL              bool   `json:"hasSSL"`
	HasZeroSSL          bool   `json:"hasZeroSSL"`
	HasTableEncryption  bool   `json:"hasTableEncryption"`
	HasBinlogEncryption bool   `json:"hasBinlogEncryption"`
	HasTmpEncryption    bool   `json:"hasTmpEncryption"`
	HasBackupEncryption bool   `json:"hasBackupEncryption"`
	HasAuditPlugins     bool   `json:"hasAuditPlugins"`
	NoEmptyPassword     bool   `json:"noEmptyPassword"`
	HasPrepareStatement bool   `json:"hasPrepareStatement"`
	HasStrongPwd        bool   `json:"hasStrongPwd"`
	HasProxies          bool   `json:"hasProxies"`
	HasParsecPlugins    bool   `json:"hasParsecPlugins"`
	HasPasswordRotation bool   `json:"hasPasswordRotation"`
	NoWeakAuthPlugin    bool   `json:"noWeakAuthPlugin"`
	NoHostnameGrants    bool   `json:"noHostnameGrants"`
	NoClearPwdConfigs   bool   `json:"noClearPwdConfigs"`
	NoClearPwdHistory   bool   `json:"noClearPwdHistory"`
	NoClearPwdBinlogs   bool   `json:"noClearPwdBinlogs"`
	HasLastLTS          bool   `json:"hasLastLTS"`
	Score               int    `json:"score"` // 0-100
	Grade               string `json:"grade"` // A/B/C/D/F

	// applied tracks which tags have received at least one result this tick.
	// Not exported; reset to nil when SecurityScore is zeroed each tick.
	applied map[string]struct{}
}

// ApplyCheck merges a per-server score result into the cluster-level score.
//
// AND semantics: the first call for a tag sets the value; subsequent calls
// (from other servers in the same tick) AND with the accumulated value.
// This ensures a cluster only passes a check when every server passes it —
// a replica that has the audit plugin cannot mask a master that does not.
//
// Unknown tags are silently ignored so new plugins don't break old repman builds.
func (s *SecurityScore) ApplyCheck(tag string, pass bool) {
	if s.applied == nil {
		s.applied = make(map[string]struct{})
	}
	_, seen := s.applied[tag]
	if seen {
		// AND: once any server fails this check the cluster fails it.
		pass = s.getCheck(tag) && pass
	}
	s.applied[tag] = struct{}{}
	s.setCheck(tag, pass)
}

func (s *SecurityScore) getCheck(tag string) bool {
	switch tag {
	case "HasSSL":
		return s.HasSSL
	case "HasZeroSSL":
		return s.HasZeroSSL
	case "HasTableEncryption":
		return s.HasTableEncryption
	case "HasBinlogEncryption":
		return s.HasBinlogEncryption
	case "HasTmpEncryption":
		return s.HasTmpEncryption
	case "HasBackupEncryption":
		return s.HasBackupEncryption
	case "HasAuditPlugins":
		return s.HasAuditPlugins
	case "NoEmptyPassword":
		return s.NoEmptyPassword
	case "HasPrepareStatement":
		return s.HasPrepareStatement
	case "HasStrongPwd":
		return s.HasStrongPwd
	case "HasProxies":
		return s.HasProxies
	case "HasParsecPlugins":
		return s.HasParsecPlugins
	case "HasPasswordRotation":
		return s.HasPasswordRotation
	case "NoWeakAuthPlugin":
		return s.NoWeakAuthPlugin
	case "NoHostnameGrants":
		return s.NoHostnameGrants
	case "NoClearPwdConfigs":
		return s.NoClearPwdConfigs
	case "NoClearPwdHistory":
		return s.NoClearPwdHistory
	case "NoClearPwdBinlogs":
		return s.NoClearPwdBinlogs
	case "HasLastLTS":
		return s.HasLastLTS
	}
	return false
}

func (s *SecurityScore) setCheck(tag string, pass bool) {
	switch tag {
	case "HasSSL":
		s.HasSSL = pass
	case "HasZeroSSL":
		s.HasZeroSSL = pass
	case "HasTableEncryption":
		s.HasTableEncryption = pass
	case "HasBinlogEncryption":
		s.HasBinlogEncryption = pass
	case "HasTmpEncryption":
		s.HasTmpEncryption = pass
	case "HasBackupEncryption":
		s.HasBackupEncryption = pass
	case "HasAuditPlugins":
		s.HasAuditPlugins = pass
	case "NoEmptyPassword":
		s.NoEmptyPassword = pass
	case "HasPrepareStatement":
		s.HasPrepareStatement = pass
	case "HasStrongPwd":
		s.HasStrongPwd = pass
	case "HasProxies":
		s.HasProxies = pass
	case "HasParsecPlugins":
		s.HasParsecPlugins = pass
	case "HasPasswordRotation":
		s.HasPasswordRotation = pass
	case "NoWeakAuthPlugin":
		s.NoWeakAuthPlugin = pass
	case "NoHostnameGrants":
		s.NoHostnameGrants = pass
	case "NoClearPwdConfigs":
		s.NoClearPwdConfigs = pass
	case "NoClearPwdHistory":
		s.NoClearPwdHistory = pass
	case "NoClearPwdBinlogs":
		s.NoClearPwdBinlogs = pass
	case "HasLastLTS":
		s.HasLastLTS = pass
	}
}

// Compute recalculates Score and Grade from the boolean fields.
func (s *SecurityScore) Compute() {
	checks := []bool{
		s.HasSSL, s.HasZeroSSL, s.HasTableEncryption, s.HasBinlogEncryption,
		s.HasTmpEncryption, s.HasBackupEncryption, s.HasAuditPlugins,
		s.NoEmptyPassword, s.HasPrepareStatement, s.HasStrongPwd, s.HasProxies,
		s.HasParsecPlugins, s.HasPasswordRotation, s.NoWeakAuthPlugin, s.NoHostnameGrants, s.NoClearPwdConfigs,
		s.NoClearPwdHistory, s.NoClearPwdBinlogs, s.HasLastLTS,
	}
	passed := 0
	for _, c := range checks {
		if c {
			passed++
		}
	}
	s.Score = passed * 100 / len(checks)
	switch {
	case s.Score >= 90:
		s.Grade = "A"
	case s.Score >= 75:
		s.Grade = "B"
	case s.Score >= 60:
		s.Grade = "C"
	case s.Score >= 40:
		s.Grade = "D"
	default:
		s.Grade = "F"
	}
}

type ClusterState struct {
	Servers       string    `json:"servers"`
	Crashes       crashList `json:"crashes"`
	IsAllDbUp     bool      `json:"provisioned"`
	RepmgrVersion string    `json:"repmgrVersion"`
	// RepmgrFullVersion is the full git-describe version (e.g. v3.1.38-40-gbfd7fb334).
	// RepmgrVersion above stays the base tag for backward compat; the BO reads this
	// to distinguish a nightly (has a -N-g<hash> suffix) from a release.
	RepmgrFullVersion string `json:"repmgrFullVersion"`
	// RepmgrReleaseLine is the release line of this build (e.g. 4.0, server.ReleaseLine): the
	// BO picks the plugin set of this line first, before reading it from the version string.
	RepmgrReleaseLine string `json:"repmgrReleaseLine"`
	// RepmgrPluginSignature is the plugin signature this build reads (pluginsig.Scheme,
	// "embedded-v1"): the BO delivers an embedded-signature set only to a build that reports it
	// (T34; a build before it refuses every plugin of such a set).
	RepmgrPluginSignature string `json:"repmgrPluginSignature"`
	// RepmgrRestartTime is when THIS repman process started (Unix seconds) — repman's
	// own restart time, distinct from the database-side SLA/uptime.
	RepmgrRestartTime int64  `json:"repmgrRestartTime"`
	RepmgrArch        string `json:"repmgrArch"`
	RepmgrOS          string `json:"repmgrOS"`
	// Peer health fields — consumed by the BO to build peer.json with health data,
	// removing the need for direct peer-to-peer HTTP polling.
	IsDown        bool `json:"isDown"`
	IsMasterDown  bool `json:"isMasterDown"`
	IsFailable    bool `json:"isFailable"`
	IsProvisioned bool `json:"isProvisioned"`
	// LastMaster: the URL of lastmaster, the master seen when the whole cluster went
	// down, so a full Galera start bootstraps it even after replication-manager restarted.
	LastMaster string `json:"lastMaster,omitempty"`
}

// ClearAppProvisioned removes the provision cookie and marks the app explicitly
// unprovisioned (so the status-cycle backfill does not re-cookie it while it briefly
// still appears running), then persists. Call this after a successful unprovision.
func (cluster *Cluster) ClearAppProvisioned(app *App) {
	if app == nil {
		return
	}
	app.DelProvisionCookie()
	app.SetUnprovisionCookie()
	cluster.Save() // the config save writes the app (T25)
}

type ClusterSLAState struct {
	SLA        state.Sla   `json:"sla"`
	SLAHistory []state.Sla `json:"slaHistory"`
}

// Save is the event: it does no I/O, it only records that this cluster wants
// saving. The single repman config-sync gate (server.go serve loop) consumes
// the flag and runs SaveCallBack — so the heavy save never rides a caller's
// goroutine or the cluster tick. See doc/implementation/config/CONFIG_SYNC.md.
// CredentialChain is the cluster's credential store chain (#2075): every credential is read
// and written through it. It is built for the current Conf, and built again when a reload
// replaces Conf.
func (cluster *Cluster) CredentialChain() *credstore.Chain {
	cluster.credChainMu.Lock()
	defer cluster.credChainMu.Unlock()
	if cluster.credChain == nil || cluster.credChain.Conf() != cluster.Conf {
		// the version store first: the config keeps the starting value (#2227 rule 1)
		cluster.credChain = credstore.NewVersionedChain(cluster.Conf, cluster.Save, cluster.versionStore())
		if cluster.ServerGlobals != nil && cluster.ServerGlobals.ServerSecrets != nil {
			// the server secrets first: the server's, never a cluster's own copy
			cluster.credChain = credstore.NewClusterChain(cluster.Conf, cluster.Save, cluster.ServerGlobals.ServerSecrets, cluster.versionStore())
		}
		// each change is a version in every active store, queued after the chain's lock (#2227)
		cluster.credChain.OnSet(cluster.onCredentialChange)
	}
	return cluster.credChain
}

func (cluster *Cluster) Save() {
	cluster.IsNeedConfigSave = true
}

// stateToSave is the cluster's runtime state as clusterstate.json carries it; the back-office
// harvests it from the config repo into clusters_state and publishes it in peer.json.
// isProvisioned is the provisioned flag SetStatus refreshes every tick (IsProvisioned), never
// IsAllDbUp, which nothing sets true (#2200).
func (cluster *Cluster) stateToSave() ClusterState {
	var clsave ClusterState
	clsave.Crashes = cluster.Crashes
	clsave.Servers = cluster.Conf.Hosts
	clsave.IsAllDbUp = cluster.IsAllDbUp
	clsave.RepmgrVersion = cluster.RepMgrVersion
	clsave.RepmgrFullVersion = cluster.RepMgrFullVersion
	clsave.RepmgrReleaseLine = cluster.RepMgrReleaseLine
	clsave.RepmgrPluginSignature = pluginsig.Scheme
	clsave.RepmgrRestartTime = cluster.RepMgrRestartTime
	clsave.RepmgrArch = cluster.Conf.GoArch
	clsave.RepmgrOS = cluster.Conf.GoOS
	clsave.IsDown = cluster.IsDown
	clsave.IsMasterDown = cluster.GetMaster() == nil || cluster.GetMaster().State == "Failed"
	clsave.IsFailable = !cluster.IsNotMonitoring && cluster.StateMachine.GetHeartbeats() > 0
	clsave.IsProvisioned = cluster.IsProvision
	if cluster.lastmaster != nil {
		clsave.LastMaster = cluster.lastmaster.URL
	}
	return clsave
}

// SaveCallBack performs the actual config persist (former Save body): the
// cluster .toml, runtime json (agents/clusterstate/sla/queryrules), and the
// peer event log. Invoked only by the repman config-sync gate.
func (cluster *Cluster) SaveCallBack() error {
	if !cluster.initConfigDone.Load() {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlDbg, "Skipping config save: cluster init not complete")
		return nil
	}
	// what this save writes is the configuration in memory from now on (ConfigSavedAsOf)
	asOf := time.Now()

	_, file, no, ok := runtime.Caller(1)
	if ok {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlDbg, "Saved called from %s#%d\n", file, no)
	}

	clsave := cluster.stateToSave()

	saveJson, _ := json.MarshalIndent(clsave, "", "\t")
	err := os.WriteFile(cluster.Conf.WorkingDir+"/"+cluster.Name+"/clusterstate.json", saveJson, 0644)
	if err != nil {
		return err
	}

	var slasave ClusterSLAState
	slasave.SLA = cluster.StateMachine.GetSla()
	slasave.SLAHistory = cluster.SLAHistory

	saveSLAJson, _ := json.MarshalIndent(slasave, "", "\t")
	err = os.WriteFile(cluster.Conf.WorkingDir+"/"+cluster.Name+"/sla.json", saveSLAJson, 0644)
	if err != nil {
		return err
	}

	saveQeueryRules, _ := json.MarshalIndent(cluster.QueryRules, "", "\t")
	err = os.WriteFile(cluster.Conf.WorkingDir+"/"+cluster.Name+"/queryrules.json", saveQeueryRules, 0644)
	if err != nil {
		return err
	}

	// Sort them so it will not push if no changes are made
	slices.SortStableFunc(cluster.Agents, func(a, b Agent) int {
		if a.Id < b.Id {
			return -1
		} else if a.Id > b.Id {
			return 1
		} else {
			return 0
		}
	})

	saveAgents, _ := json.MarshalIndent(cluster.Agents, "", "\t")

	err = os.WriteFile(cluster.Conf.WorkingDir+"/"+cluster.Name+"/agents.json", saveAgents, 0644)
	if err != nil {
		return err
	}

	// the app secrets changed since the last save become versions (#2306), then the local
	// versioned file of the secrets, written here only (#2227 rule 2, T25)
	cluster.versionAppSecrets()
	versionErr := cluster.ReconcileSecretVersionStore()

	has_changed := false

	if cluster.Conf.ConfRewrite {
		// Check and inject config
		cluster.CheckInjectConfig()

		// a setter changed a BackupRestic* field: archive 1 carries it into the save (#2077)
		cluster.Conf.SyncArchiveFromConfig()
		// a setter or inject.toml changed a Vault* field: the primary Vault entry carries it (#2227)
		cluster.Conf.SyncSecretKvFromConfig()

		// Save the main configuration file
		changed, err := cluster.SaveConfigFile()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn, "Error during save cluster config: %s", err)
			return err
		}
		if cluster.appConfigInSection() {
			// the apps are in the file just written: the files they came from become backups
			cluster.retireMigratedAppFiles()
		}

		if changed {
			has_changed = true
		}

		// Checksum decrypted value to prevent unnecessary file
		new_ih, err := cluster.Conf.GetImmutableChecksum()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn, "Error during checksum immutable config: %s", err)
		}
		old_ih, ok := cluster.CheckSumConfig["plain-immutable"]

		new_sh, err := cluster.Conf.GetSecretChecksum()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn, "Error during checksum secret config: %s", err)
		}
		old_sh, ok2 := cluster.CheckSumConfig["plain-secret"]

		non_secret_change := !ok || !bytes.Equal(old_ih.Sum(nil), new_ih.Sum(nil))
		secret_change := !ok2 || !bytes.Equal(old_sh.Sum(nil), new_sh.Sum(nil))
		if non_secret_change {
			cluster.CheckSumConfig["plain-immutable"] = new_ih
		}

		if secret_change {
			cluster.CheckSumConfig["plain-secret"] = new_sh
		}

		// Only save if the value is changed, or if a file left a secret out (no key): written
		// again at each save, the secret comes back encrypted once the key can be read (ERR00151)
		if non_secret_change || secret_change || cluster.secretsWithheld.In("immutable.toml", "cache.toml") {

			// a rewrite for a secret left out pushes only when the file changed
			has_changed = has_changed || non_secret_change || secret_change
			// Save the immutable configuration file
			changed, err := cluster.SaveImmutableConfig()
			has_changed = has_changed || changed
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn, "Error during save cluster immutable config: %s", err)
				return err
			}

			// Save the cache configuration file
			if err := cluster.SaveCacheConfig(); err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn, "Error during save cluster cache config: %s", err)
				return err
			}
		}

		_, err = cluster.Overwrite()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn, "Error during Overwriting: %s", err)
		}

		if !cluster.appConfigInSection() {
			// app-config-in-section off: each app keeps its apps/<app>.toml file
			changed, _ = cluster.SaveAppConfigs()
			if changed {
				has_changed = true
			}
		}
	}

	if has_changed {
		cluster.IsNeedGitPush = true
	}
	// a version file not written is a save not complete: the credentials it keeps are not on disk
	if versionErr == nil {
		cluster.configSavedAsOf.Store(asOf.UnixNano())
	}

	return nil
}

// ConfigSavedAsOf is the start of the last save of this cluster the config-sync gate
// completed, whether the files changed or not: the files on disk hold the configuration in
// memory at that time. A save that started before a change and ended after it does not carry
// the change, so it is the start that counts. Zero before the first save.
func (cluster *Cluster) ConfigSavedAsOf() time.Time {
	if n := cluster.configSavedAsOf.Load(); n != 0 {
		return time.Unix(0, n)
	}
	return time.Time{}
}

// WaitsConfigSave tells whether a WaitConfigSaved is waiting for the config-sync gate and no save
// completed since it asked: one early gate cycle per request, never a cycle every tick for a
// waiter already served.
func (cluster *Cluster) WaitsConfigSave() bool {
	if cluster.configSaveWaiters.Load() <= 0 {
		return false
	}
	return cluster.configSavedAsOf.Load() <= cluster.configSaveAskedAt.Load()
}

// configSaveWaitFloor is the shortest wait of WaitConfigSaved (a variable for the tests).
var configSaveWaitFloor = 30 * time.Second

// WaitConfigSaved asks for a save (the event) and waits for the config-sync gate, the single
// writer of the files (T25), to complete one that started after the ask: the files on disk
// then hold the configuration in memory now. It waits two gate periods at most (30 s at
// least): a cycle still busy skips one gate. An error when no such save completed in time; a
// standby repman never saves.
func (cluster *Cluster) WaitConfigSaved() error {
	// the gate runs its next cycle a tick later instead of at its period while someone waits
	asked := time.Now()
	cluster.configSaveAskedAt.Store(asked.UnixNano())
	cluster.configSaveWaiters.Add(1)
	defer cluster.configSaveWaiters.Add(-1)
	cluster.Save()
	wait := 2 * time.Duration(cluster.Conf.MonitoringTicker) * 60 * time.Second
	if wait < configSaveWaitFloor {
		wait = configSaveWaitFloor
	}
	for deadline := asked.Add(wait); !cluster.ConfigSavedAsOf().After(asked); time.Sleep(500 * time.Millisecond) {
		if time.Now().After(deadline) {
			return fmt.Errorf("no config save completed within %s", wait)
		}
	}
	return nil
}

func (cluster *Cluster) SaveConfigFile() (bool, error) {
	var has_changed bool

	filePath := cluster.Conf.WorkingDir + "/" + cluster.Name + "/" + cluster.Name + ".toml"
	header := "[saved-" + cluster.Name + "]\ntitle = \"" + cluster.Name + "\" \n"

	// Marshal and write TOML configuration
	readconf, err := toml.Marshal(*cluster.Conf)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Error marshalling toml: %s", err)
		return false, err
	}

	// Load TOML and sort keys
	t, err := toml.LoadBytes(readconf)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Error loading toml: %s", err)
		return false, err
	}

	s := t
	keys := t.Keys()
	keys = misc.SortKeysAsc(keys)

	// Build the full content in memory: the save is written durably
	// (temp file fsynced, rename, directory fsynced) and key-diffed against the previous save to derive
	// config change events (see cluster_eventlog.go).
	var buf bytes.Buffer
	buf.WriteString(header)
	// the secrets that cannot be encrypted (no key): left out, never written in clear (F9)
	var withheld []string

	// a cluster on an [orchestrator.<name>] block: prov-orchestrator is saved as the block's
	// name (in memory it holds the type). The keys the block sets are saved too, as they are in
	// memory (the block's values, ResolveOrchestrator): the cluster's file holds a copy of its
	// orchestrator's values, written at each change of the block, for the BO's per-cluster
	// reload (#2657). The block stays the source of truth: the cluster never changes one (409).
	if cluster.Conf.ProvOrchestratorName != "" {
		s.Set("prov-orchestrator", cluster.Conf.ProvOrchestratorName)
	}

	for _, key := range keys {
		_, ok := cluster.Conf.GetImmuableFlag(key)
		if ok && isDynamicResourceKey(key) {
			// a resource set in /etc is saved too: the start keeps the /etc value while it is
			// there, and takes this one, not the setting's default, once it is removed (#2142)
			ok = false
		}
		_, dynamic := cluster.Conf.GetDynamicFlag(key)
		_, secret := cluster.Conf.Secrets.Lookup(key)
		if !ok && config.IsInstanceDefaultKey(key) {
			// the cluster's orchestrator is always saved, also at the setting's default: inherited
			// at creation or chosen, it is the cluster's, and a later change of the instance
			// default never moves it (#2657)
			continue
		}
		if ok || config.IsArchiveLegacyKey(key) || cluster.Conf.ArchiveHoldsSecret(key) || cluster.Conf.SecretKvHoldsLegacyKey(key) {
			// a legacy archive key is carried by the archive list (#2077), a secret the
			// connected archive holds by its entry (#2088), a vault-* key by the primary
			// Vault entry (#2227)
			s.Delete(key)
		} else if isVersionedKey(key) {
			// a versioned secret: the config keeps its starting value while a versioned store
			// keeps the current one (#2227 rule 1); without one the config is the store and
			// holds the current value (#2269)
			s.Delete(key)
			cluster.keepCurrentCredentialInConfig(key)
			if raw, ok := cluster.Conf.GetDynamicFlag(key); ok && raw != nil && fmt.Sprintf("%v", raw) != "" {
				if v, ok := cluster.startingValueEncrypted(fmt.Sprintf("%v", raw)); ok {
					buf.WriteString(key + " = \"" + v + "\"\n")
				} else {
					withheld = append(withheld, key)
				}
			}
		} else if secret && dynamic {
			// a secret the dynamic config store holds (#2075): written whatever its raw
			// field says, a value set at runtime (rotation, API) survives the restart
			s.Delete(key)
			cluster.writeSecretLine(&buf, key, &withheld)
		} else {
			v, ok := cluster.Conf.DefaultFlagMap[key]
			if ok && fmt.Sprintf("%v", s.Get(key)) == fmt.Sprintf("%v", v) && !cluster.Conf.InstanceOrchestratorValueDiffers(key, s.Get(key)) {
				// at the setting's default: left out, unless the instance would give the
				// cluster another value at the next load (an empty value is empty, #2681)
				s.Delete(key)
			} else if !ok {
				s.Delete(key)
			} else if _, ok = cluster.Conf.Secrets.Lookup(key); ok {
				s.Delete(key)
				//to encrypt credentials before writting in the config file
				cluster.writeSecretLine(&buf, key, &withheld)
			}
		}
	}
	// before the write: the event log never takes a secret left out for an unset
	cluster.secretsWithheld.Set(filepath.Base(filePath), withheld)

	s.WriteTo(&buf)

	// the archive list, unless a config file pins it (#2077)
	if _, pinned := cluster.Conf.GetImmuableFlag("archive"); !pinned {
		archives, err := cluster.Conf.ArchivesToml("saved-" + cluster.Name)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Error rendering the archive list: %s", err)
			return false, err
		}
		buf.WriteString(archives)
	}

	// the indexes of an analytic child's denormalize mode, unless a config file pins them
	if !cluster.ReplicationPluginIndexesPinned() {
		indexes, err := cluster.Conf.ReplicationPluginIndexesToml("saved-" + cluster.Name)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Error rendering the index list: %s", err)
			return false, err
		}
		buf.WriteString(indexes)
	}

	// the apps, one entry each, unless they keep their own files (APP_CONFIG_SECTION.md)
	if cluster.appConfigInSection() {
		apps, err := cluster.AppsToml("saved-" + cluster.Name)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Error rendering the app list: %s", err)
			return false, err
		}
		buf.WriteString(apps)
	}

	// the credential store entries, unless a config file pins them (#2227)
	if _, pinned := cluster.Conf.GetImmuableFlag("secret-kv"); !pinned {
		stores, err := cluster.Conf.SecretKvsToml("saved-" + cluster.Name)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Error rendering the credential store list: %s", err)
			return false, err
		}
		buf.WriteString(stores)
	}

	// the settings of the external snapshot plugins, unless a config file pins them (#2456)
	if _, pinned := cluster.Conf.GetImmuableFlag("snapshot-plugin"); !pinned {
		entries, err := cluster.Conf.SnapshotPluginEntriesToml("saved-" + cluster.Name)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Error rendering the snapshot plugin settings: %s", err)
			return false, err
		}
		buf.WriteString(entries)
	}

	// the settings of the external replication plugins, unless a config file pins them
	if _, pinned := cluster.Conf.GetImmuableFlag("repl-plugin"); !pinned {
		entries, err := cluster.Conf.ReplPluginEntriesToml("saved-" + cluster.Name)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Error rendering the replication plugin settings: %s", err)
			return false, err
		}
		buf.WriteString(entries)
	}

	// the S3 provider list, unless the config does not keep it (#2155)
	providersInConfig := cluster.s3ProvidersInConfig()
	if providersInConfig {
		providers, err := cluster.S3ProvidersToml("saved-" + cluster.Name)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Error rendering the S3 provider list: %s", err)
			return false, err
		}
		buf.WriteString(providers)
	}

	has_changed, err = cluster.saveConfigArtifact(filePath, buf.Bytes(), "saved-"+cluster.Name, true)
	if err == nil && providersInConfig {
		cluster.markS3ProvidersInConfig()
	}
	if err == nil && has_changed {
		// Stamp the last time the persisted cluster config actually hit disk.
		// Exposed via the API and GUI so operators (and the config-persistence
		// regtest) can tell "changed in memory" from "written to the datadir
		// <cluster>.toml that startup reads back".
		cluster.LastConfigSaveToDisk = time.Now()
	}
	return has_changed, err
}

func (cluster *Cluster) SaveImmutableConfig() (bool, error) {
	// Get Sorted Keys
	keys := make([]string, 0)
	for key := range config.CopyImmuableFlags(cluster.Conf.ImmuableFlagMap) {
		keys = append(keys, key)
	}

	keys = misc.SortKeysAsc(keys)

	var buf bytes.Buffer
	var withheld []string
	for _, key := range keys {
		if config.IsAliasKey(key) {
			// a legacy name is never written: its current name carries the value, encrypted
			// when it is a secret (rpluser for replication-credential, F9)
			continue
		}
		val, _ := cluster.Conf.GetImmuableFlag(key)
		_, ok := cluster.Conf.Secrets.Lookup(key)
		if ok && isVersionedKey(key) {
			// the file's starting value, never the current one (#2227 rule 1)
			if v, ok := cluster.startingValueEncrypted(fmt.Sprintf("%v", val)); ok {
				buf.WriteString(key + " = \"" + v + "\"\n")
			} else {
				withheld = append(withheld, key)
			}
		} else if ok {
			cluster.writeSecretLine(&buf, key, &withheld)
		} else {
			if fmt.Sprintf("%T", val) == "string" {
				buf.WriteString(key + " = \"" + fmt.Sprintf("%v", val) + "\"\n")
			} else {
				buf.WriteString(key + " = " + fmt.Sprintf("%v", val) + "\n")
			}
		}
	}

	cluster.secretsWithheld.Set("immutable.toml", withheld)
	return cluster.saveConfigArtifact(cluster.Conf.WorkingDir+"/"+cluster.Name+"/immutable.toml", buf.Bytes(), "", true)
}

func (cluster *Cluster) SaveCacheConfig() error {
	filePath := cluster.Conf.WorkingDir + "/" + cluster.Name + "/cache.toml"
	file, err := os.OpenFile(filePath, os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0666)
	if err != nil {
		if os.IsPermission(err) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn, "File permission denied: %s", filePath)
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Error opening file: %s", err)
		}
		return err
	}
	defer file.Close()

	keys := make([]string, 0)
	for key := range config.CopyImmuableFlags(cluster.Conf.ImmuableFlagMap) {
		keys = append(keys, key)
	}

	keys = misc.SortKeysAsc(keys)

	var withheld []string
	for _, key := range keys {
		if _, ok := cluster.Conf.Secrets.Lookup(key); ok {
			cluster.writeSecretLine(file, key, &withheld)
		}
	}
	cluster.secretsWithheld.Set("cache.toml", withheld)

	return nil
}

// writeSecretLine writes the line of secret key to w, its value as a saved file keeps it
// (encrypted, GetEncryptedValueFromMemory), or adds key to withheld when the value cannot be
// encrypted (no key): a secret is never written in clear (F9), ERR00151 names it.
func (cluster *Cluster) writeSecretLine(w io.StringWriter, key string, withheld *[]string) {
	if v, ok := cluster.GetEncryptedValueFromMemory(key); ok {
		w.WriteString(key + " = \"" + v + "\"\n")
		return
	}
	*withheld = append(*withheld, key)
}

func (cluster *Cluster) Overwrite() (bool, error) {
	var has_changed bool

	if cluster.Conf.ConfRewrite {
		readconf, _ := toml.Marshal(*cluster.Conf)
		t, _ := toml.LoadBytes(readconf)
		s := t
		keys := t.Keys()
		keys = misc.SortKeysAsc(keys)

		// the secrets that cannot be encrypted (no key): left out, never written in clear (F9)
		var withheld []string
		for _, key := range keys {
			if cluster.Conf.OrchestratorBlockOwns(key) {
				// a key of the cluster's orchestrator block is the block's value, changed in the
				// block, never a change of the cluster over its configuration file: no overwrite
				// line, no WARN0102 (#2657)
				s.Delete(key)
				continue
			}
			v, ok := cluster.Conf.GetImmuableFlag(key)
			if !ok {
				s.Delete(key)
			} else {

				if ok && fmt.Sprintf("%v", s.Get(key)) == fmt.Sprintf("%v", v) && (cluster.Conf.Secrets.Get(key).Value == cluster.Conf.Secrets.Get(key).OldValue || cluster.Conf.Secrets.Get(key).OldValue == "") {
					s.Delete(key)
				} else if _, ok = cluster.Conf.Secrets.Lookup(key); ok && cluster.Conf.Secrets.Get(key).Value != v {
					v, encrypted := cluster.GetEncryptedValueFromMemory(key)
					if v != "" {
						s.Set(key, v)
					} else {
						s.Delete(key)
					}
					if !encrypted {
						withheld = append(withheld, key)
					}
				}

			}
			// a secret left in the file holds its ciphertext, never the field in clear (F9)
			if _, secret := cluster.Conf.Secrets.Lookup(key); secret && cluster.Conf.EncryptSecretInTree(s, key, cluster.GetEncryptedValueFromMemory) {
				withheld = append(withheld, key)
			}
		}
		cluster.secretsWithheld.Set("overwrite.toml", withheld)

		var buf bytes.Buffer
		buf.WriteString("[overwrite-" + cluster.Name + "]\n")
		s.WriteTo(&buf)

		var err error
		has_changed, err = cluster.saveConfigArtifact(cluster.Conf.WorkingDir+"/"+cluster.Name+"/overwrite.toml", buf.Bytes(), "overwrite-"+cluster.Name, true)
		if err != nil {
			return has_changed, err
		}

	}

	return has_changed, nil
}

// GetEncryptedValueFromMemory is the value a saved file keeps for secret key: the in-memory
// value encrypted (GetStableEncryptedValue), "" for a key with no save case or a Vault path. ok is
// false when the value cannot be encrypted (no key): the caller leaves key out of the file and
// names it (WithheldSecrets), a secret is never written in clear (F9).
func (cluster *Cluster) GetEncryptedValueFromMemory(key string) (string, bool) {
	switch key {
	case "api-credentials", "api-credentials-external":
		var tab_ApiUser []string
		lst_Users := strings.Split(cluster.Conf.Secrets.Get(key).Value, ",")
		for ind := range lst_Users {
			user_pass := strings.Split(lst_Users[ind], ":")
			if APIuser, ok := cluster.GetAPIUsers()[user_pass[0]]; ok {
				tab_ApiUser = append(tab_ApiUser, APIuser.User+":"+APIuser.Password)
			}
		}
		return cluster.Conf.GetStableEncryptedValue(key, strings.Join(tab_ApiUser, ","))
	case "db-servers-credential":
		if cluster.Conf.IsPath(cluster.Conf.User) && cluster.Conf.IsVaultUsed() {
			return "", true
		}
		return cluster.Conf.GetStableEncryptedValue(key, cluster.GetDbUser()+":"+cluster.GetDbPass())
	case "monitoring-write-heartbeat-credential":
		return cluster.Conf.GetStableEncryptedValue(key, cluster.GetMonitorWriteHearbeatUser()+":"+cluster.GetMonitorWriteHeartbeatPass())
	case "onpremise-ssh-credential":
		return cluster.Conf.GetStableEncryptedValue(key, cluster.GetOnPremiseSSHUser()+":"+cluster.GetOnPremiseSSHPass())

	case "replication-credential":
		if cluster.Conf.IsPath(cluster.Conf.RplUser) && cluster.Conf.IsVaultUsed() {
			return "", true
		}
		return cluster.Conf.GetStableEncryptedValue(key, cluster.GetRplUser()+":"+cluster.GetRplPass())
	case "shardproxy-credential":
		if cluster.Conf.IsPath(cluster.Conf.MdbsProxyCredential) && cluster.Conf.IsVaultUsed() {
			return "", true
		}
		return cluster.Conf.GetStableEncryptedValue(key, cluster.GetShardUser()+":"+cluster.GetShardPass())
	case "backup-restic-password":
		return cluster.Conf.GetStableEncryptedValue("backup-restic-password", cluster.Conf.GetDecryptedValue("backup-restic-password"))
	case "replication-plugin-feed-cloud18-password", "replication-plugin-publish-cloud18-password":
		return cluster.Conf.GetStableEncryptedValue(key, cluster.Conf.GetDecryptedValue(key))
	case "backup-verification-credential":
		return cluster.Conf.GetStableEncryptedValue("backup-verification-credential", cluster.Conf.GetDecryptedValue("backup-verification-credential"))
	case "haproxy-password":
		return cluster.Conf.GetStableEncryptedValue("haproxy-password", cluster.Conf.GetDecryptedValue("haproxy-password"))
	case "proxmox-api-token":
		return cluster.Conf.GetStableEncryptedValue("proxmox-api-token", cluster.Conf.GetDecryptedValue("proxmox-api-token"))
	case "maxscale-pass":
		return cluster.Conf.GetStableEncryptedValue("maxscale-pass", cluster.Conf.GetDecryptedValue("maxscale-pass"))
	case "myproxy-password":
		return cluster.Conf.GetStableEncryptedValue("proxysql-password", cluster.Conf.GetDecryptedValue("proxysql-password"))
	case "proxysql-password":
		if cluster.Conf.IsPath(cluster.Conf.ProxysqlPassword) && cluster.Conf.IsVaultUsed() {
			return "", true
		}
		return cluster.Conf.GetStableEncryptedValue("proxysql-password", cluster.Conf.GetDecryptedValue("proxysql-password"))
	case "proxyjanitor-password":
		return cluster.Conf.GetStableEncryptedValue("proxyjanitor-password", cluster.Conf.GetDecryptedValue("proxyjanitor-password"))
	case "vault-secret-id":
		return cluster.Conf.GetStableEncryptedValue("vault-secret-id", cluster.Conf.GetDecryptedValue("vault-secret-id"))
	case "opensvc-p12-secret":
		return cluster.Conf.GetStableEncryptedValue("opensvc-p12-secret", cluster.Conf.GetDecryptedValue("opensvc-p12-secret"))
	case "backup-restic-aws-access-secret":
		return cluster.Conf.GetStableEncryptedValue("backup-restic-aws-access-secret", cluster.Conf.GetDecryptedValue("backup-restic-aws-access-secret"))
	case "backup-streaming-aws-access-secret":
		return cluster.Conf.GetStableEncryptedValue("backup-streaming-aws-access-secret", cluster.Conf.GetDecryptedValue("backup-streaming-aws-access-secret"))
	case "arbitration-external-secret":
		return cluster.Conf.GetStableEncryptedValue("arbitration-external-secret", cluster.Conf.GetDecryptedValue("arbitration-external-secret"))
	case "alert-pushover-user-token":
		return cluster.Conf.GetStableEncryptedValue("alert-pushover-user-token", cluster.Conf.GetDecryptedValue("alert-pushover-user-token"))
	case "alert-pushover-app-token":
		return cluster.Conf.GetStableEncryptedValue("alert-pushover-app-token", cluster.Conf.GetDecryptedValue("alert-pushover-app-token"))
	case "alert-alertmanager-password", "alert-alertmanager-bearer-token", "alert-telegram-bot-token":
		return cluster.Conf.GetStableEncryptedValue(key, cluster.Conf.GetDecryptedValue(key))
	case "mail-smtp-password":
		return cluster.Conf.GetStableEncryptedValue("mail-smtp-password", cluster.Conf.GetDecryptedValue("mail-smtp-password"))
	case "assistant-llm-api-key":
		return cluster.Conf.GetStableEncryptedValue("assistant-llm-api-key", cluster.Conf.GetDecryptedValue("assistant-llm-api-key"))
	case "api-oauth-client-secret":
		return cluster.Conf.GetStableEncryptedValue("api-oauth-client-secret", cluster.Conf.GetDecryptedValue("api-oauth-client-secret"))
	case "cloud18-gitlab-password":
		return cluster.Conf.GetStableEncryptedValue("cloud18-gitlab-password", cluster.Conf.GetDecryptedValue("cloud18-gitlab-password"))
	case "cloud18-dba-user-credentials":
		return cluster.Conf.GetStableEncryptedValue(key, cluster.GetDbaUser()+":"+cluster.GetDbaPass())
	case "cloud18-sponsor-user-credentials":
		return cluster.Conf.GetStableEncryptedValue(key, cluster.GetSponsorUser()+":"+cluster.GetSponsorPass())
	case "git-acces-token":
		return cluster.Conf.GetStableEncryptedValue("git-acces-token", cluster.Conf.GetDecryptedValue("git-acces-token"))
	case "git-pull-access-token":
		return cluster.Conf.GetStableEncryptedValue("git-pull-access-token", cluster.Conf.GetDecryptedValue("git-pull-access-token"))
	case "vault-token":
		return cluster.Conf.GetStableEncryptedValue("vault-token", cluster.Conf.GetDecryptedValue("vault-token"))
	case "monitoring-tunnel-credential", "registry-consul-credential", "registry-consul-token", "mysqlrouter-pass",
		"cloud18-domain-secret", "prov-app-template-repo-password", "prov-docker-registry-credentials":
		return cluster.Conf.GetStableEncryptedValue(key, cluster.Conf.GetDecryptedValue(key))
	case "proxysql-user":
		// the user goes with proxysql-password: a Vault path is kept as it is, like the password's
		if cluster.Conf.IsPath(cluster.Conf.ProxysqlUser) && cluster.Conf.IsVaultUsed() {
			return "", true
		}
		return cluster.Conf.GetStableEncryptedValue(key, cluster.Conf.GetDecryptedValue(key))
	default:
		return "", true
	}
}

func (cluster *Cluster) configureSnapshotMetadataExtractorConcurrency(concurrency int) {
	manager := cluster.getSnapshotMetadataManager()
	if manager == nil {
		return
	}
	if concurrency <= 0 {
		concurrency = snapshotMetadataExtractorConcurrency
	}
	var logDeferred bool
	var logApplied bool
	var inFlight int
	var previous int
	manager.extractorSemMu.Lock()
	if manager.extractorSem == nil {
		manager.extractorSem = make(chan struct{}, concurrency)
		manager.extractorSemCap = concurrency
		manager.extractorSemPending = 0
		manager.extractorSemMu.Unlock()
		return
	}
	previous = manager.extractorSemCap
	if previous == concurrency {
		manager.extractorSemPending = 0
		manager.extractorSemMu.Unlock()
		return
	}
	inFlight = len(manager.extractorSem)
	if inFlight > 0 {
		manager.extractorSemPending = concurrency
		logDeferred = true
		manager.extractorSemMu.Unlock()
	} else {
		manager.extractorSem = make(chan struct{}, concurrency)
		manager.extractorSemCap = concurrency
		manager.extractorSemPending = 0
		logApplied = true
		manager.extractorSemMu.Unlock()
	}
	if logDeferred {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlInfo,
			"Deferring snapshot metadata extractor concurrency update (in-flight=%d): current=%d requested=%d",
			inFlight, previous, concurrency)
	}
	if logApplied {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlInfo,
			"Snapshot metadata extractor concurrency set to %d (previous %d)", concurrency, previous)
	}
}

func (cluster *Cluster) tryApplySnapshotMetadataExtractorConcurrency() {
	manager := cluster.getSnapshotMetadataManager()
	if manager == nil {
		return
	}
	var pending int
	var previous int
	manager.extractorSemMu.Lock()
	pending = manager.extractorSemPending
	if pending == 0 {
		manager.extractorSemMu.Unlock()
		return
	}
	if manager.extractorSem != nil && len(manager.extractorSem) > 0 {
		manager.extractorSemMu.Unlock()
		return
	}
	previous = manager.extractorSemCap
	manager.extractorSem = make(chan struct{}, pending)
	manager.extractorSemCap = pending
	manager.extractorSemPending = 0
	manager.extractorSemMu.Unlock()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlInfo,
		"Snapshot metadata extractor concurrency updated to %d (previous %d)", pending, previous)
}

func (cluster *Cluster) getSnapshotMetadataManager() *snapshotMetadataManager {
	if cluster == nil {
		return nil
	}
	if cluster.snapshotMetadata == nil {
		cluster.snapshotMetadata = newSnapshotMetadataManager(cluster)
	}
	if cluster.snapshotMetadata.cache == nil {
		cluster.snapshotMetadata.cache = newSnapshotMetadataCache()
	}
	return cluster.snapshotMetadata
}

func (cluster *Cluster) InitAgent(conf config.Config) {
	*cluster.Conf = conf
	cluster.agentFlagCheck()
	if conf.LogFile != "" {
		var err error
		cluster.logPtr, err = os.Create(conf.LogFile)
		if err != nil {
			log.Error("Cannot open logfile, disabling for the rest of the session")
			conf.LogFile = ""
		}
	}
}

func (cluster *Cluster) ReloadConfig(conf config.Config) {
	// reloadMu excludes Run()'s tick body (see its declaration) for the
	// whole rebuild: Conf/state-machine/Servers replacement below is not
	// safe to run concurrently with a tick's topology discovery or Phase
	// 1/2/3 monitoring work reading/writing the same fields.
	cluster.reloadMu.Lock()
	defer cluster.reloadMu.Unlock()

	// Drain any tick-spawned fire-and-forget goroutines still running from
	// the tick that just released reloadMu (see tickWG's declaration). Safe
	// to call here: reloadMu being held blocks Run() from starting a new
	// tick, so no concurrent Add() can race this Wait().
	//
	// Bounded, not indefinite: some tracked work (rolling jobs upgrade,
	// script/reseed deployment, restic fetch) is a genuinely long per-server
	// operational job that can run for minutes, not the quick cluster-state
	// touch tickWG exists to catch. Waiting on it forever here would freeze
	// the whole monitor loop for this cluster -- reloadMu stays held for as
	// long as the wait does, and Run() needs reloadMu for every subsequent
	// tick, so a stuck drain silently stops the ticker with no panic (the
	// stuck goroutine itself is doing real work, not asleep). Past the
	// timeout, proceed anyway: residual overlap with one long job is a
	// smaller risk than reload never completing at all.
	if !cluster.waitTickDrain(reloadDrainTimeout) {
		cluster.LogModulePrintf(true, config.ConstLogModGeneral, config.LvlWarn,
			"ReloadConfig(%s): proceeding after %s with tick goroutines still running", cluster.Name, reloadDrainTimeout)
	}

	cluster.Lock()
	// the app list is the loaded one and what changed it since (APP_CONFIG_SECTION.md): a reload
	// decodes the saved entries again without their checks, and the running apps hold these
	conf.Apps = cluster.Conf.Apps
	*cluster.Conf = conf
	cluster.Conf.MigrateArchives()
	cluster.Conf.MigrateSecretKvs()
	cluster.Conf.ParseJobsExecOverrides()
	cluster.Unlock()
	cluster.warnReservedPrefixSecretKvs()
	// the backups already read glued to the archive list as the config is (#2091)
	go cluster.glueCatalogue()

	cluster.StateMachine.SetFailoverState()
	cluster.ResetStates()
	cluster.InitFromConf()

	wg := new(sync.WaitGroup)
	wg.Add(1)
	go cluster.TopologyDiscover(wg)
	wg.Wait()
	cluster.ServerIdList = cluster.GetDBServerIdList()
	cluster.StateMachine.RemoveFailoverState()

	// Phase 3a: refresh cached intra-cluster conflict state.
	cluster.RefreshGatewayConflicts()
	cluster.WithdrawConflictedGatewayRoutes()

	// Phase 3b: cache cross-cluster conflicts and withdraw stale fragments —
	// same policy as 3a and startup.  Peer routes come only from clusters that
	// appear before this one in clusterOrder (first-wins priority).
	// RefreshGatewayConflicts above replaced the map with fresh intra-conflicts;
	// MarkGatewayConflicts below adds cross-cluster ones without overwriting them.
	if cluster.Conf.PrimaryGatewayService() != "" {
		var priorRoutes [][]config.Route
		for _, name := range cluster.clusterOrder {
			if name == cluster.Name {
				break
			}
			peer, ok := cluster.clusterList[name]
			if !ok || peer == nil {
				continue
			}
			if peer.Conf.SharesGateway(cluster.Conf) { // #1873: peers share any gateway
				priorRoutes = append(priorRoutes, peer.OwnGatewayRoutesAny()...)
			}
		}
		if conflicts, _ := cluster.DetectCrossClusterGatewayConflicts(priorRoutes); len(conflicts) > 0 {
			cluster.MarkGatewayConflicts(conflicts)
			cluster.WithdrawConflictedGatewayRoutes()
		}
	}
}

func (cluster *Cluster) FailoverForce() error {
	sf := stateFile{Name: "/tmp/mrm" + cluster.Name + ".state"}
	err := sf.access()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Could not create state file")
	}
	err = sf.read()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Could not read values from state file: %v", err)
	} else {
		cluster.FailoverCtr = int(sf.Count)
		cluster.FailoverTs = sf.Timestamp
	}
	cluster.newServerList()
	//if err != nil {
	//	return err
	//}

	wg := new(sync.WaitGroup)
	wg.Add(1)
	err = cluster.TopologyDiscover(wg)
	wg.Wait()

	if err != nil {
		for _, s := range cluster.StateMachine.GetStates() {
			if i := strings.IndexByte(s, '\n'); i >= 0 {
				s = s[:i]
			}
			cluster.LogPrint(s)
		}
		// Test for ERR00012 - No master detected
		if cluster.StateMachine.CurState.Search("ERR00012") {
			for _, s := range cluster.Servers {
				if s.State == "" {
					s.SetState(stateFailed)
					// if cluster.Conf.LogLevel > 2 {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "State failed set by state detection ERR00012")
					// }
					cluster.master = s
				}
			}
		} else {
			return err

		}
	}
	if cluster.GetMaster() == nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Could not find a failed server in the hosts list")
		return errors.New("ERROR: Could not find a failed server in the hosts list")
	}
	if cluster.Conf.FailLimit > 0 && cluster.FailoverCtr >= cluster.Conf.FailLimit {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Failover has exceeded its configured limit of %d. Remove /tmp/mrm.state file to reinitialize the failover counter", cluster.Conf.FailLimit)
		return errors.New("ERROR: Failover has exceeded its configured limit")
	}
	rem := (cluster.FailoverTs + cluster.Conf.FailTime) - time.Now().Unix()
	if cluster.Conf.FailTime > 0 && rem > 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Failover time limit enforced. Next failover available in %d seconds", rem)
		return errors.New("ERROR: Failover time limit enforced")
	}
	if cluster.MasterFailover(true) {
		sf.Count++
		sf.Timestamp = cluster.FailoverTs
		err := sf.write()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Could not write values to state file:%s", err)
		}
	}
	return nil
}

func (cluster *Cluster) SwitchOver() {
	cluster.switchoverChan <- true
}

func (cluster *Cluster) Close() {

	for _, server := range cluster.Servers {
		defer server.Conn.Close()
	}
	cluster.CloseAllDBLogWriters()
}

func (cluster *Cluster) ResetFailoverCtr() {
	cluster.FailoverCtr = 0
	cluster.FailoverTs = 0

	for _, server := range cluster.Servers {
		server.DelayStat.ResetDelayStat()
	}
}

func (cluster *Cluster) agentFlagCheck() {

	// if slaves option has been supplied, split into a slice.
	if cluster.Conf.Hosts != "" {
		cluster.hostList = strings.Split(cluster.Conf.Hosts, ",")
	} else {
		log.Fatal("No hosts list specified")
	}
	if len(cluster.hostList) > 1 {
		log.Fatal("Agent can only monitor a single host")
	}

}

func (cluster *Cluster) BackupLogs() {
	if !cluster.Conf.SchedulerDatabaseLogs {
		return
	}
	for _, s := range cluster.Servers {
		if s != nil {
			s.JobBackupErrorLog()
			s.JobBackupSlowQueryLog()
			s.JobBackupSqlErrorLog()
			s.JobBackupAuditLog()
		}

	}
}

func (cluster *Cluster) ClearOldCookies() {
	for _, s := range cluster.Servers {
		if s == nil {
			continue
		}

		s.DelWaitAuditlogCookie()
		s.DelWaitErrorlogCookie()
		s.DelWaitSqlErrorlogCookie()
		s.DelWaitSlowqueryCookie()
	}
}

// ReconcileRestoredAPIJobs converts restored-but-unfinished API-mode jobs on
// every server into a terminal error state. Must only be called on a genuine
// process startup (see the cluster.initiated gate in InitFromConf) — calling
// it on a cluster settings reload would wrongly interrupt a job that started
// after the reload, not before a process restart.
func (cluster *Cluster) ReconcileRestoredAPIJobs() {
	for _, s := range cluster.Servers {
		if s == nil {
			continue
		}
		s.ReconcileRestoredAPIJobs()
	}
}
func (cluster *Cluster) RotateLogs() {
	for _, s := range cluster.Servers {
		s.RotateSystemLogs()
	}
}

func (cluster *Cluster) ResetCrashes() {
	cluster.Crashes = nil
}

// buildVariableChangeIgnoreSet builds the set of variable names to exclude from
// temporal change detection. Merges three sources:
// 1. Static config list (monitoring-variable-change-ignore)
// 2. MariaDB 10.1+: GLOBAL_VALUE_ORIGIN = 'AUTO' from INFORMATION_SCHEMA
// 3. MySQL 8.0+: SET_USER IS NULL from performance_schema.variables_info
func (cluster *Cluster) buildVariableChangeIgnoreSet(srv *ServerMonitor) map[string]bool {
	ignore := make(map[string]bool)

	// 1. Static config list
	if cluster.Conf.MonitorVariableChangeIgnore != "" {
		for _, v := range strings.Split(cluster.Conf.MonitorVariableChangeIgnore, ",") {
			v = strings.TrimSpace(strings.ToUpper(v))
			if v != "" {
				ignore[v] = true
			}
		}
	}

	// 2. Dynamic: query auto-tuned variables from the server
	if srv.Conn != nil {
		if srv.IsMariaDB() && srv.DBVersion.GreaterEqual("10.1") {
			// MariaDB 10.1+ exposes GLOBAL_VALUE_ORIGIN in INFORMATION_SCHEMA
			rows, err := srv.Conn.Query("SELECT UPPER(VARIABLE_NAME) FROM INFORMATION_SCHEMA.SYSTEM_VARIABLES WHERE GLOBAL_VALUE_ORIGIN = 'AUTO'")
			if err == nil {
				defer rows.Close()
				for rows.Next() {
					var name string
					if rows.Scan(&name) == nil {
						ignore[name] = true
					}
				}
			}
		} else if srv.DBVersion.IsMySQLOrPerconaGreater8() {
			// MySQL 8.0+: performance_schema.variables_info tracks who set each variable
			rows, err := srv.Conn.Query("SELECT UPPER(VARIABLE_NAME) FROM performance_schema.variables_info WHERE SET_USER IS NULL AND SET_TIME IS NOT NULL")
			if err == nil {
				defer rows.Close()
				for rows.Next() {
					var name string
					if rows.Scan(&name) == nil {
						ignore[name] = true
					}
				}
			}
		}
	}

	return ignore
}

// variableExceptions lists variables that legitimately differ between servers
// and should be excluded from cross-server diff (MonitorVariablesDiff).
var variableExceptions = map[string]bool{
	// PostgreSQL: what differs by ROLE between a primary and its standbys
	"IN_HOT_STANDBY":        true,
	"PRIMARY_CONNINFO":      true,
	"PRIMARY_SLOT_NAME":     true,
	"TRANSACTION_READ_ONLY": true,
	"PORT":                  true,
	"SERVER_ID":             true,
	"PID_FILE":              true,
	"WSREP_NODE_NAME":       true,
	"LOG_BIN_INDEX":         true,
	"LOG_BIN_BASENAME":      true,
	"LOG_ERROR":             true,
	"READ_ONLY":             true,
	"IN_TRANSACTION":        true,
	"GTID_SLAVE_POS":        true,
	"GTID_CURRENT_POS":      true,
	"GTID_BINLOG_POS":       true,
	"GTID_BINLOG_STATE":     true,
	"GENERAL_LOG_FILE":      true,
	"TIMESTAMP":             true,
	"SLOW_QUERY_LOG_FILE":   true,
	"REPORT_HOST":           true,
	"SERVER_UUID":           true,
	"GTID_PURGED":           true,
	"HOSTNAME":              true,
	"SUPER_READ_ONLY":       true,
	"GTID_EXECUTED":         true,
	"WSREP_DATA_HOME_DIR":   true,
	"REPORT_PORT":           true,
	"SOCKET":                true,
	"DATADIR":               true,
	"THREAD_POOL_SIZE":      true,
	"RELAY_LOG":             true,
	"RELAY_LOG_BASENAME":    true,
	"RELAY_LOG_INDEX":       true,
	"LOG_SLOW_QUERY_FILE":   true,
	"PLUGIN_DIR":            true,
	"SERVER_UID":            true,
	// each node's own address: the provisioning binds every server to its host name, a
	// group member and a Galera node announce their own address to the others (#2180)
	"BIND_ADDRESS":                    true,
	"GROUP_REPLICATION_LOCAL_ADDRESS": true,
	"WSREP_NODE_ADDRESS":              true,
	"WSREP_NODE_INCOMING_ADDRESS":     true,
	"WSREP_SST_RECEIVE_ADDRESS":       true,
}

func (cluster *Cluster) MonitorVariablesDiff() {
	if !cluster.Conf.MonitorVariableDiff {
		return
	}
	// The master is read once: the tick runs this next to other work that changes the master (the
	// minority fail-safe of a split brain detached it during the scan, and the next GetMaster() of the
	// loop was nil: the monitor process stopped).
	master := cluster.GetMaster()
	if master == nil {
		return
	}
	masterVariables := master.Variables.ToNewMap()
	exceptVariables := variableExceptions
	hasDiff := false
	var alldiff []VariableDiff
	for k, v := range masterVariables {
		var myvardiff VariableDiff
		var myvalues []Diff
		myvalues = append(myvalues, Diff{Server: master.URL, Role: "leader", VariableValue: v})
		for _, s := range cluster.slaves {
			slaveVariables := s.Variables.ToNewMap()
			if slaveVariables[k] != v && !exceptVariables[k] {
				myvalues = append(myvalues, Diff{Server: s.URL, Role: "replica", VariableValue: slaveVariables[k]})
				hasDiff = true
			}
		}
		if len(myvalues) > 1 {
			myvardiff.VariableName = k
			myvardiff.DiffValues = myvalues
			alldiff = append(alldiff, myvardiff)
		}
	}
	if hasDiff {
		// Deterministic order: alldiff is built from map iteration, which is
		// random per run — sort so the signature, log order and state
		// description are stable across checks.
		sort.Slice(alldiff, func(i, j int) bool { return alldiff[i].VariableName < alldiff[j].VariableName })
		sig := variableDiffSignature(alldiff)
		changed := sig != cluster.variableDiffSignature
		cluster.variableDiffSignature = sig
		cluster.DiffVariables = alldiff
		// Log details and persist the file only when the diff set actually
		// changed — re-logging identical diffs on every check flooded the log.
		if changed {
			cluster.SaveVariableDiff(alldiff)
			for _, d := range alldiff {
				for _, dv := range d.DiffValues {
					if dv.Role != "leader" {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
							"Variable %s differs on %s (%s): %s", d.VariableName, dv.Server, dv.Role, dv.VariableValue)
					}
				}
			}
		}
		// Re-assert the state on every run so it stays open while the diff persists.
		cluster.SetState("WARN0084", state.State{
			ErrType:   "WARNING",
			ErrDesc:   fmt.Sprintf(clusterError["WARN0084"], cluster.FormatVariableDiffTable(alldiff)),
			ErrFrom:   "MON",
			ServerUrl: master.URL,
		})
	} else {
		cluster.DiffVariables = nil
		cluster.variableDiffSignature = ""
	}
}

// variableDiffSignature returns a stable identity for a variable diff set so
// MonitorVariablesDiff can detect real changes between runs.
func variableDiffSignature(diffs []VariableDiff) string {
	var b strings.Builder
	for _, d := range diffs {
		for _, dv := range d.DiffValues {
			fmt.Fprintf(&b, "%s|%s|%s\n", d.VariableName, dv.Server, dv.VariableValue)
		}
	}
	return b.String()
}

func (cluster *Cluster) FormatVariableDiffTable(diffs []VariableDiff) string {
	varW, srvW, roleW, valW := len("Variable"), len("Server"), len("Role"), len("Value")
	type row struct{ v, s, r, val string }
	var rows []row
	for _, d := range diffs {
		for _, dv := range d.DiffValues {
			r := row{d.VariableName, dv.Server, dv.Role, dv.VariableValue}
			if len(r.v) > varW {
				varW = len(r.v)
			}
			if len(r.s) > srvW {
				srvW = len(r.s)
			}
			if len(r.r) > roleW {
				roleW = len(r.r)
			}
			if len(r.val) > valW {
				valW = len(r.val)
			}
			rows = append(rows, r)
		}
	}
	f := fmt.Sprintf("%%-%ds | %%-%ds | %%-%ds | %%-%ds", varW, srvW, roleW, valW)
	sep := fmt.Sprintf(f, strings.Repeat("-", varW), strings.Repeat("-", srvW), strings.Repeat("-", roleW), strings.Repeat("-", valW))
	sep = strings.ReplaceAll(sep, " | ", "-+-")
	var b strings.Builder
	fmt.Fprintf(&b, f, "Variable", "Server", "Role", "Value")
	b.WriteString("\n")
	b.WriteString(sep)
	for _, r := range rows {
		b.WriteString("\n")
		fmt.Fprintf(&b, f, r.v, r.s, r.r, r.val)
	}
	return b.String()
}

// SaveVariableDiff persists the variable diff to a JSON file in the cluster's working directory.
func (cluster *Cluster) SaveVariableDiff(diff []VariableDiff) {
	path := filepath.Join(cluster.WorkingDir, "variable-diff.json")
	data, err := json.MarshalIndent(diff, "", "  ")
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Encoding variable diff: %s", err)
		return
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Writing variable-diff.json: %s", err)
	}
}

// MonitorVariablesChange detects when a variable value changes over time on any
// server (temporal change, not cross-server diff). Compares current Variables
// with PrevVariables snapshot and calls the monitoring-variable-change-script.
func (cluster *Cluster) MonitorVariablesChange() {
	if !cluster.Conf.MonitorVariableChange {
		return
	}
	for _, srv := range cluster.Servers {
		if srv == nil || srv.State == stateFailed || srv.State == stateUnconn || srv.Variables == nil {
			// Reset snapshot on failure/disconnect so recovery diff is clean
			if srv != nil && srv.PrevVariables != nil && (srv.State == stateFailed || srv.State == stateUnconn) {
				srv.PrevVariables = nil
			}
			continue
		}
		if srv.PrevVariables == nil {
			// First run or post-recovery: snapshot current variables, no diff yet
			srv.PrevVariables = config.FromStringSyncMap(nil, srv.Variables)
			continue
		}
		currentVars := srv.Variables.ToNewMap()
		prevVars := srv.PrevVariables.ToNewMap()

		// Build ignore set: static config + dynamic SQL query
		ignoreSet := cluster.buildVariableChangeIgnoreSet(srv)

		var sb strings.Builder
		sb.WriteString("--- " + srv.URL + " (before)\n")
		sb.WriteString("+++ " + srv.URL + " (after)\n")
		changeCount := 0

		// Detect changed and removed variables
		for k, old := range prevVars {
			if ignoreSet[k] {
				continue
			}
			if v, exists := currentVars[k]; !exists {
				sb.WriteString("- " + k + " = " + old + "\n")
				changeCount++
			} else if old != v {
				sb.WriteString("- " + k + " = " + old + "\n")
				sb.WriteString("+ " + k + " = " + v + "\n")
				changeCount++
			}
		}
		// Detect new variables (in current but not in prev)
		for k, v := range currentVars {
			if ignoreSet[k] {
				continue
			}
			if _, exists := prevVars[k]; !exists {
				sb.WriteString("+ " + k + " = " + v + "\n")
				changeCount++
			}
		}

		if changeCount > 0 {
			diffStr := sb.String()
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
				"Variable change detected on %s: %d variable(s) changed", srv.URL, changeCount)
			cluster.LogVariableChange.Add(s18log.HttpMessage{
				Group:     cluster.Name,
				Level:     "INFO",
				Timestamp: time.Now().Format("2006-01-02 15:04:05"),
				Text:      fmt.Sprintf("Server %s: %d variable(s) changed\n%s", srv.URL, changeCount, diffStr),
				Module:    config.ConstLogModUncategorized,
			})
			cluster.BashScriptVariableChange(srv.URL, diffStr)
		}

		// Update snapshot
		srv.PrevVariables = config.FromStringSyncMap(nil, srv.Variables)
	}
}

func (cluster *Cluster) MonitorMasterTableSchema() error {
	cmaster := cluster.GetMaster()
	if cmaster == nil {
		return fmt.Errorf("No master found")
	}

	if cmaster.State == stateFailed || cmaster.State == stateMaintenance || cmaster.State == stateUnconn {
		return fmt.Errorf("Master is not in a valid state")
	}
	if cmaster.Conn == nil {
		return fmt.Errorf("Master connection is not established")
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Monitoring master table schema on %s", cmaster.URL)
	cmaster.Conn.SetConnMaxLifetime(3595 * time.Second)

	tables, tablelist, logs, err := dbhelper.GetTables(cmaster.Conn, cmaster.DBVersion, cluster.Conf.MonitorSchemaColumns, cluster.Conf.MonitorSchemaIndexes, cluster.Conf.MonitorSchemaScanTimeout)
	cluster.LogSQL(logs, err, cmaster.URL, "Monitor", config.LvlDbg, "Could not fetch master tables %s", err)
	if err != nil {
		return err
	}
	cmaster.Tables = tablelist

	var tableCluster []string
	var duplicates []*ServerMonitor
	var tottablesize, totindexsize int64
	for _, t := range tables {
		duplicates = nil
		tableCluster = nil
		tottablesize += t.DataLength
		totindexsize += t.IndexLength
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Lookup for table %s", t.TableSchema+"."+t.TableName)

		duplicates = append(duplicates, cmaster)
		tableCluster = append(tableCluster, cluster.GetName())
		oldtable, err := cmaster.GetTableFromDict(t.TableSchema + "." + t.TableName)
		haschanged := false
		changeType := ""
		if err != nil {
			if err.Error() == "Empty" {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Init table %s", t.TableSchema+"."+t.TableName)
				haschanged = true
				changeType = "init"
			} else {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "New table %s", t.TableSchema+"."+t.TableName)
				haschanged = true
				changeType = "new"
			}
		} else {
			if oldtable.TableCrc != t.TableCrc {
				haschanged = true
				changeType = "altered"
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Change table %s", t.TableSchema+"."+t.TableName)
			}
			t.TableSync = oldtable.TableSync
		}

		if haschanged && changeType != "init" {
			var oldCols []dbhelper.Column
			if err == nil {
				oldCols = oldtable.TableColumns
			}
			diff := columnDiff(t.TableSchema, t.TableName, oldCols, t.TableColumns)
			cluster.LogDDL.Add(s18log.HttpMessage{
				Group:     cluster.Name,
				Level:     "INFO",
				Timestamp: time.Now().Format("2006-01-02 15:04:05"),
				Text:      fmt.Sprintf("Server %s: %s %s.%s\n%s", cmaster.URL, changeType, t.TableSchema, t.TableName, diff),
				Module:    config.ConstLogModUncategorized,
			})
			cluster.BashScriptSchemaChange(cmaster.URL, t.TableSchema, t.TableName, changeType, oldCols, t.TableColumns)
		}

		// If shardproxy is enabled, check for duplicates in child clusters
		if cluster.Conf.MdbsProxyOn {
			for _, cl := range cluster.clusterList {
				if cl.Conf.MdbsProxyOn && cl.Conf.ClusterHead == cluster.Name {
					m := cl.GetMaster()
					if m != nil {
						cltbldef, _ := m.GetTableFromDict(t.TableSchema + "." + t.TableName)
						if cltbldef.TableName == t.TableName {
							duplicates = append(duplicates, m)
							tableCluster = append(tableCluster, cl.GetName())
							cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Found duplicate table %s in %s", t.TableSchema+"."+t.TableName, m.URL)
						}
					}
				}
			}
			t.TableClusters = strings.Join(tableCluster, ",")
			tables[t.TableSchema+"."+t.TableName] = t

			if haschanged {
				for _, pri := range cluster.Proxies {
					if sh, ok := pri.(TableSharder); ok {
						sh.AddShardTable(t.TableSchema, t.TableName, serverHandles(duplicates))
					}
				}
			}
		}
	}

	// Detect dropped tables: in old cache but not in current scan
	oldTables := cmaster.DictTables.ToNewMap()
	for fqn, oldT := range oldTables {
		if _, exists := tables[fqn]; !exists {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Dropped table %s", fqn)
			diff := columnDiff(oldT.TableSchema, oldT.TableName, oldT.TableColumns, nil)
			cluster.LogDDL.Add(s18log.HttpMessage{
				Group:     cluster.Name,
				Level:     "INFO",
				Timestamp: time.Now().Format("2006-01-02 15:04:05"),
				Text:      fmt.Sprintf("Server %s: dropped %s\n%s", cmaster.URL, fqn, diff),
				Module:    config.ConstLogModUncategorized,
			})
			cluster.BashScriptSchemaChange(cmaster.URL, oldT.TableSchema, oldT.TableName, "dropped", oldT.TableColumns, nil)
		}
	}

	cluster.WorkLoad.DBIndexSize = totindexsize
	cluster.WorkLoad.DBTableSize = tottablesize

	// Enrich BLOB/TEXT candidate columns with MariaDB compression detection and
	// a bounded-sample observed average byte length, consumed by the
	// plugin-schema-lob-compression schema advisor plugin. No-op on non-MariaDB
	// and for tables under the minimum candidate size; every query is bounded
	// and failures are skipped silently — see dbhelper.EnrichLobColumns.
	if cluster.Conf.MonitorSchemaColumns {
		lobLogs := dbhelper.EnrichLobColumns(cmaster.Conn, cmaster.DBVersion, tables)
		cluster.LogSQL(lobLogs, nil, cmaster.URL, "Monitor", config.LvlDbg, "LOB column enrichment on %s", cmaster.URL)
	}

	cmaster.DictTables = dbhelper.FromNormalTablesMap(cmaster.DictTables, tables)

	return nil
}

func (cluster *Cluster) MonitorAllSlavesTableSchema() {
	for _, sl := range cluster.slaves {
		cluster.MonitorSlaveTableSchema(sl)
	}
}

func (cluster *Cluster) MonitorSlaveTableSchema(sl *ServerMonitor) error {
	if sl.State == stateFailed || sl.State == stateMaintenance || sl.State == stateUnconn {
		return fmt.Errorf("Slave is not in a valid state")
	}

	if sl.Conn == nil {
		return fmt.Errorf("Slave connection is not established")
	}

	sl.Conn.SetConnMaxLifetime(3595 * time.Second)
	tables, tablelist, logs, err := dbhelper.GetTables(sl.Conn, sl.DBVersion, cluster.Conf.MonitorSchemaColumns, cluster.Conf.MonitorSchemaIndexes, cluster.Conf.MonitorSchemaScanTimeout)
	cluster.LogSQL(logs, err, sl.URL, "Monitor", config.LvlDbg, "Could not fetch slave tables %s", err)
	if err != nil {
		return err
	}
	sl.Tables = tablelist
	sl.DictTables = dbhelper.FromNormalTablesMap(sl.DictTables, tables)

	return nil
}

func (cluster *Cluster) CompareSchemaBetweenMasterAndSlave(sl *ServerMonitor) ([]string, []string) {
	diffs := make([]string, 0)
	ignored := make([]string, 0)

	master := cluster.GetMaster() // read once, as MonitorVariablesDiff: the tick runs this next to master changes
	if master == nil || sl == nil {
		return diffs, ignored
	}

	masterTables := master.DictTables.ToNewMap()
	slTables := sl.DictTables.ToNewMap()

	masterKeys := make([]string, 0, len(masterTables))
	for tblname := range masterTables {
		masterKeys = append(masterKeys, tblname)
	}
	slices.Sort(masterKeys)

	for _, tblname := range masterKeys {
		mtbl := masterTables[tblname]
		if cluster.IsInSchemaIgnore(tblname) {
			ignored = append(ignored, tblname)
			continue
		}
		stbl, ok := slTables[tblname]
		if !ok {
			diffs = append(diffs, fmt.Sprintf("Table %s missing on slave %s", tblname, sl.URL))
			continue
		}

		tbldiffs := make([]string, 0, 3)
		if mtbl.TableCrc != stbl.TableCrc {
			metaDiffs := make([]string, 0, 4)
			if mtbl.Engine != stbl.Engine {
				metaDiffs = append(metaDiffs, fmt.Sprintf("engine %s -> %s", mtbl.Engine, stbl.Engine))
			}
			if mtbl.RowFormat != stbl.RowFormat {
				metaDiffs = append(metaDiffs, fmt.Sprintf("row_format %s -> %s", mtbl.RowFormat, stbl.RowFormat))
			}
			if mtbl.TableCollation != stbl.TableCollation {
				metaDiffs = append(metaDiffs, fmt.Sprintf("collation %s -> %s", mtbl.TableCollation, stbl.TableCollation))
			}
			if mtbl.CreateOptions != stbl.CreateOptions {
				metaDiffs = append(metaDiffs, fmt.Sprintf("create_options %s -> %s", mtbl.CreateOptions, stbl.CreateOptions))
			}
			if len(metaDiffs) > 0 {
				tbldiffs = append(tbldiffs, "metadata: ("+strings.Join(metaDiffs, ", ")+")")
			}

			columnsAvailable := mtbl.TableColumnsCrc64 != 0 && stbl.TableColumnsCrc64 != 0 && mtbl.TableColumnMap != nil && stbl.TableColumnMap != nil
			indexesAvailable := mtbl.TableIndexesCrc64 != 0 && stbl.TableIndexesCrc64 != 0 && mtbl.TableIndexMap != nil && stbl.TableIndexMap != nil
			if mtbl.TableColumnsCrc64 != stbl.TableColumnsCrc64 {
				if columnsAvailable {
					coldiffs := mtbl.ColumnDiffs(stbl, sl.URL)
					if len(coldiffs) > 0 {
						tbldiffs = append(tbldiffs, "columns: ("+strings.Join(coldiffs, ", ")+")")
					}
				} else {
					tbldiffs = append(tbldiffs, "columns: diff (details unavailable)")
				}
			}
			if mtbl.TableIndexesCrc64 != stbl.TableIndexesCrc64 {
				if indexesAvailable {
					idxdiffs := mtbl.IndexDiffs(stbl, sl.URL)
					if len(idxdiffs) > 0 {
						tbldiffs = append(tbldiffs, "indexes: ("+strings.Join(idxdiffs, ", ")+")")
					}
				} else {
					tbldiffs = append(tbldiffs, "indexes: diff (details unavailable)")
				}
			}
			if len(tbldiffs) == 0 {
				if !columnsAvailable && !indexesAvailable {
					tbldiffs = append(tbldiffs, "table crc differs; column/index details unavailable")
				} else {
					tbldiffs = append(tbldiffs, "table crc differs, no column or index differences found")
				}
			}
		}
		if len(tbldiffs) > 0 {
			diffs = append(diffs, fmt.Sprintf("Table %s differs on slave %s -> %s", tblname, sl.URL, strings.Join(tbldiffs, " ")))
		}
	}

	slaveKeys := make([]string, 0, len(slTables))
	for tblname := range slTables {
		slaveKeys = append(slaveKeys, tblname)
	}
	slices.Sort(slaveKeys)

	for _, tblname := range slaveKeys {
		_, ok := masterTables[tblname]
		if !ok {
			if cluster.IsInSchemaIgnore(tblname) {
				ignored = append(ignored, tblname)
				continue
			}
			diffs = append(diffs, fmt.Sprintf("Extra table %s found on slave %s", tblname, sl.URL))
		}
	}

	return diffs, ignored
}

func (cluster *Cluster) MonitorTableSchemaDiff() {
	if !cluster.Conf.MonitorSchemaChange {
		return
	}

	if !cluster.Conf.MonitorSchemaOnReplicas {
		return
	}

	for _, sl := range cluster.slaves {
		if sl == nil {
			continue
		}

		diffs, _ := cluster.CompareSchemaBetweenMasterAndSlave(sl)
		diffs = append(diffs, cluster.eventSchemaDiffLines(sl)...)
		if len(diffs) > 0 {
			cluster.postgresSchemaSyncOnDiff(sl) // logical replication: the subscriber gets the DDL
			cluster.SchemaStateMachine.AddState("WARN0164", state.State{ErrType: "WARNING", ErrKey: "WARN0164", ErrDesc: fmt.Sprintf(clusterError["WARN0164"], sl.URL, strings.Join(diffs, "\n")), ErrFrom: "MON", ServerUrl: sl.URL})
		}
	}
}

func (cluster *Cluster) MonitorSchema() {
	if !cluster.Conf.MonitorSchemaChange && atomic.LoadInt32(&cluster.SchemaMonitorRequested) == 0 {
		return
	}
	if cluster.StateMachine.IsInSchemaMonitor() {
		return
	}
	// give workload time
	if !(cluster.StateMachine.SchemaMonitorEndTime+60 < time.Now().Unix()) {
		return
	}
	if atomic.LoadInt32(&cluster.SchemaMonitorRequested) == 1 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
			"Running on-demand schema scan")
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Starting schema monitoring")

	cluster.StateMachine.SetMonitorSchemaState()
	defer func() {
		cluster.StateMachine.RemoveMonitorSchemaState()
		atomic.StoreInt32(&cluster.SchemaMonitorRequested, 0)
	}()

	err := cluster.MonitorMasterTableSchema()
	if err == nil {
		// Refresh the wire v3 Tables snapshot handed to schema plugins.
		cluster.RefreshSchemaWireTables()
	}
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error during schema monitoring: %s", err)
	}

	if cluster.Conf.MonitorSchemaOnReplicas {
		cluster.MonitorAllSlavesTableSchema()
	}
	cluster.MonitorEventSchema()
}

func (cluster *Cluster) MonitorQueryRules() {
	if !cluster.Conf.MonitorQueryRules {
		return
	}
	// exit early
	if !cluster.Conf.ProxysqlOn {
		return
	}
	for _, pri := range cluster.Proxies {
		if prx, ok := pri.(QueryRuleRouter); ok {
			qr := prx.TrackedQueryRules()
			for _, rule := range qr {
				var myRule config.QueryRule
				if clrule, ok := cluster.QueryRules[rule.Id]; ok {
					myRule = clrule

					// Handle existing proxies list
					var proxyIds []string
					if clrule.Proxies != "" {
						proxyIds = strings.Split(clrule.Proxies, ",")
					}

					// Check if current proxy already tracked
					found := false
					for _, prxid := range proxyIds {
						if pri.GetId() == prxid {
							found = true
							break
						}
					}

					if !found {
						proxyIds = append(proxyIds, pri.GetId())
					}

					myRule.Proxies = strings.Join(proxyIds, ",")
				} else {
					myRule.Id = rule.Id
					myRule.UserName = rule.UserName
					myRule.Digest = rule.Digest
					myRule.Match_Digest = rule.Match_Digest
					myRule.Match_Pattern = rule.Match_Pattern
					myRule.MirrorHostgroup = rule.MirrorHostgroup
					myRule.DestinationHostgroup = rule.DestinationHostgroup
					myRule.Multiplex = rule.Multiplex
					myRule.Proxies = pri.GetId()
				}
				cluster.QueryRules[rule.Id] = myRule
			}
		}
	}
}

// Arbitration Only works for GTID now need crash info fetch from arbitrator to do better
func (cluster *Cluster) LostArbitration(realmasterurl string) {

	//need to join real master via change master
	realmaster := cluster.GetServerFromURL(realmasterurl)
	if realmaster == nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Can't found elected master from server list on lost arbitration")
		return
	}
	master := cluster.GetMaster()
	if master == nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Can't found failed master on lost arbitration")
		return
	}
	if cluster.Conf.ArbitrationFailedMasterScript != "" {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Calling abitration failed for master script")
		out, err := exec.Command(cluster.Conf.ArbitrationFailedMasterScript, master.Host, master.Port).CombinedOutput()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "%s", err)
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Arbitration failed master script complete: %s", string(out))
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Arbitration failed attaching failed master %s to electected master :%s", master.URL, realmaster.URL)
		logs, err := master.SetReplicationGTIDCurrentPosFromServer(realmaster, LinkByArbitration)
		cluster.LogSQL(logs, err, realmaster.URL, "Arbitration", config.LvlErr, "Failed in GTID rejoin lost master to winner master %s", err)

	}
}

// AddProxy registers a new proxy.
//
// Id is only hashed from cluster/name/write-port (SetID, prx_set.go), so
// two different proxy families sharing the same address and write port
// would hash to the same Id -- blocked below rather than allowing
// GetProxyFromName (prx_get.go) to later resolve API actions against
// whichever one happens to come first in cluster.Proxies. The rejection is
// also recorded on StateMachine (ERR00108, config/error.go), not just
// logged, so a caller that doesn't check AddProxy's own (void) return --
// every current caller, including newProxyList (prx.go) -- still has
// somewhere to see that a configured proxy silently never made it into
// cluster.Proxies.
//
// Name is deliberately NOT blocked from colliding across different-type
// proxies here: two proxies sharing a name but configured with distinct
// write ports is a normal, valid setup (e.g. HAProxy and ProxySQL colocated
// on the same host, which must run on different ports to coexist at all),
// and AddProxy has no orchestrator context to know whether that pair is
// actually going to collide downstream. It only does for Kubernetes and
// OpenSVC, whose object-naming schemes key on name alone, never type
// (k8sProxyServiceName/k8sProxyDeploymentName/k8sProxyPVCName,
// prov_k8s_prx.go; OpenSVCProvisionProxyService's own
// cluster.Name+"/svc/"+pri.GetName(), prov_opensvc_prx.go) -- guarded at
// provision time instead, closer to the orchestrator that actually cares
// (k8sProxyNameOwnedByDifferentType, prov_k8s_prx.go; OpenSVC's own guard
// is a documented follow-up, not yet implemented -- see "Known
// limitations" in doc/implementation/cluster/KUBERNETES_PROVISIONING.md).
func (c *Cluster) AddProxy(prx DatabaseProxy) {
	prx.SetCluster(c)
	prx.SetID()
	for _, existing := range c.Proxies {
		if existing.GetId() == prx.GetId() {
			c.LogModulePrintf(c.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr,
				"Refusing to add proxy %s %s:%d: Id collides with already-registered proxy %s %s:%d -- use distinct addresses or write ports",
				prx.GetType(), prx.GetName(), prx.GetWritePort(), existing.GetType(), existing.GetName(), existing.GetWritePort())
			if c.StateMachine != nil {
				c.StateMachine.AddState("ERR00108", state.State{ErrType: "ERROR",
					ErrDesc: fmt.Sprintf(clusterError["ERR00108"], prx.GetType(), prx.GetName(), existing.GetType(), existing.GetName()),
					ErrFrom: "PROXY", ServerUrl: prx.GetName()})
			}
			return
		}
	}
	prx.SetDataDir()
	prx.SetServiceName(c.Name)
	c.LogModulePrintf(c.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "New proxy monitored %s: %s:%s", prx.GetType(), prx.GetHost(), prx.GetPort())
	prx.SetState(stateSuspect)
	c.Proxies = append(c.Proxies, prx)
}

func (c *Cluster) AddApp(app *App) error {
	if err := c.initializeAppForRegistration(app); err != nil {
		return err
	}
	c.Lock()
	c.Apps = append(c.Apps, app)
	c.bumpAppListVersion()
	c.Unlock()

	return nil
}

func (cluster *Cluster) ConfigDiscovery() error {
	master := cluster.GetMaster()
	if master == nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Cluster configuration discovery can only be done on a valid leader")
		return errors.New("Cluster configuration discovery can only be done on a valid leader")
	}
	cluster.Configurator.ConfigDiscovery(master.Variables, master.Plugins)
	cluster.SetDBCoresFromConfigurator()
	cluster.SetDBMemoryFromConfigurator()
	cluster.SetDBIOPSFromConfigurator()
	cluster.SetTagsFromConfigurator()
	return nil
}

func (cluster *Cluster) ReloadCertificates() {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Reload cluster TLS certificates")
	for _, srv := range cluster.Servers {
		srv.CertificatesReload()
	}
	for _, pri := range cluster.Proxies {
		pri.CertificatesReload()
	}
}

// appListVersion returns a monotonic version for Cluster.Apps structural changes.
// It is used by sync/apply flows to detect stale snapshots without taking
// additional coarse cluster locks in hot paths.
func (cluster *Cluster) appListVersion() uint64 {
	return atomic.LoadUint64(&cluster.appListEpoch)
}

func (cluster *Cluster) bumpAppListVersion() {
	atomic.AddUint64(&cluster.appListEpoch, 1)
}

func (cluster *Cluster) ResetStates() {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Reset cluster states")
	cluster.SetUnDiscovered()
	cluster.slaves = nil
	cluster.master = nil
	cluster.oldMaster = nil
	cluster.vmaster = nil
	//cluster.Servers = nil
	//cluster.Proxies = nil
	//
	cluster.ServerIdList = nil
	//cluster.hostList = nil
	//cluster.clusterList = nil
	cluster.proxyList = nil
	cluster.ProxyIdList = nil
	cluster.AppIdList = nil
	//cluster.FailoverCtr = 0
	cluster.SetFailoverCtr(0)
	//cluster.FailoverTs = 0
	cluster.SetFailTime(0)
	cluster.WorkLoad.Connections = 0
	cluster.WorkLoad.CpuThreadPool = 0.0
	cluster.WorkLoad.CpuUserStats = 0.0
	cluster.SLAHistory = nil
	//
	cluster.Crashes = nil

	cluster.IsAllDbUp = false
	cluster.IsDown = true
	cluster.IsClusterDown = true
	cluster.IsProvision = false
	cluster.IsNotMonitoring = true

	cluster.canFlashBack = true
	cluster.CanInitNodes = true
	cluster.CanConnectVault = true
	cluster.runOnceAfterTopology = true
	cluster.testStopCluster = true
	cluster.testStartCluster = true

	//cluster.StateMachine.RemoveFailoverState()
}

// DecryptSecretsFromVault replaces each credential whose config value is a Vault path by the
// value the primary Vault holds there (#2227: one sign-in for all of them).
func (cluster *Cluster) DecryptSecretsFromVault() {
	if !cluster.Conf.IsVaultUsed() {
		return
	}
	errs, err := cluster.primaryVault().Resolve(context.Background(), cluster.Conf)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModVault, config.LvlErr, "Unable to sign in to Vault (%s): %v", cluster.Conf.VaultAuth, err)
		return
	}
	for k, err := range errs {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModVault, config.LvlWarn, "Unable to get %s Vault secret: %v", k, err)
	}
}

func (cluster *Cluster) RefreshDatabaseConfigs() error {
	for _, srv := range cluster.Servers {
		if srv == nil {
			continue
		}

		err := srv.GetDatabaseConfig()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Could not refresh database config for %s: %s", srv.URL, err)
		}
	}

	return nil
}

// trackFileLog keeps a file logger hook of the cluster so CloseFileLogs closes it.
func (cluster *Cluster) trackFileLog(h log.Hook) {
	if c, ok := h.(io.Closer); ok {
		cluster.fileLogsMu.Lock()
		cluster.fileLogs = append(cluster.fileLogs, c)
		cluster.fileLogsMu.Unlock()
	}
}

// CloseFileLogs closes the cluster's file loggers: a line logged after it is dropped, so the
// working directory of a deleted cluster is never created again by a late SQL log line (its
// presence alone made the name unusable).
func (cluster *Cluster) CloseFileLogs() {
	cluster.fileLogsMu.Lock()
	logs := cluster.fileLogs
	cluster.fileLogs = nil
	cluster.fileLogsMu.Unlock()
	for _, c := range logs {
		c.Close()
	}
}
