// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Author: Guillaume Lefranc <guillaume@signal18.io>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package server

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"hash/crc64"
	"io"
	"log/syslog"
	"net"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/pprof"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"

	"golang.org/x/sync/singleflight"

	"net/http"
	_ "net/http/pprof"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/improbable-eng/grpc-web/go/grpcweb"
	"github.com/mitchellh/mapstructure"
	"github.com/pelletier/go-toml"
	"github.com/spf13/viper"
	"google.golang.org/grpc"
	"gopkg.in/natefinch/lumberjack.v2"

	"github.com/sirupsen/logrus"
	clog "github.com/sirupsen/logrus"
	log "github.com/sirupsen/logrus"
	lSyslog "github.com/sirupsen/logrus/hooks/syslog"
	"github.com/sirupsen/logrus/hooks/writer"

	termbox "github.com/nsf/termbox-go"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/manager"
	"github.com/signal18/replication-manager/etc"
	"github.com/signal18/replication-manager/graphite"
	repmanmcp "github.com/signal18/replication-manager/mcp"
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/peer"
	"github.com/signal18/replication-manager/plugins/kvstore"

	// the proxy implementations under plugins/proxies register their kind at init
	// the alert channels under plugins/alerts register their kind at init
	_ "github.com/signal18/replication-manager/plugins/alerts/builtin"
	_ "github.com/signal18/replication-manager/plugins/monitors/builtin"
	"github.com/signal18/replication-manager/plugins/proxies"
	_ "github.com/signal18/replication-manager/plugins/proxies/builtin"
	"github.com/signal18/replication-manager/regtest"
	"github.com/signal18/replication-manager/repmanv3"
	"github.com/signal18/replication-manager/share"
	"github.com/signal18/replication-manager/utils/alert/mailer"
	"github.com/signal18/replication-manager/utils/cron"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/githelper"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/netguard"
	"github.com/signal18/replication-manager/utils/s18log"
	sharedlog "github.com/signal18/replication-manager/utils/s18log/shared"
	"github.com/signal18/replication-manager/utils/s3fuse"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/signal18/replication-manager/utils/tty"
	"github.com/spf13/pflag"
)

var RepMan *ReplicationManager

type ReplicationManager struct {
	credChain                    *kvstore.Chain // CredentialChain (#2075)
	credChainMu                  sync.Mutex
	orchestratorBlocksMu         sync.Mutex                         // serializes the orchestrators API changes (api_orchestrators.go)
	orchestratorEvents           orchestratorEventProvenance        // the blocks' event-log provenance (orchestrator_blocks_eventlog.go)
	serverSecrets                serverSecrets                      // the server level's versions and file (server_secret_level.go)
	serverSecretKv               serverSecretKv                     // the server level's credential stores (server_secret_kv.go)
	selfServiceMu                sync.Mutex                         // guards selfServiceSnap and selfServiceVerdicts
	selfServiceVerdicts          map[string]selfServiceVerdict      // identity -> enabled-script verdict within the cache TTL
	selfServiceFlight            singleflight.Group                 // one snapshot computation, one script run per identity, at a time
	peerSessionMu                sync.Mutex                         // guards peerSessions
	peerSessions                 map[string]peerSessionEntry        // user|infrastructure -> login on that infrastructure, see server_cloud18_infra.go
	selfServiceSnap              *selfServiceSnapshot               // cached self-service status, see server_selfservice.go
	OpenSVC                      opensvc.Collector                  `json:"-"`
	Version                      string                             `json:"version"`
	Fullversion                  string                             `json:"fullVersion"`
	ToolsVersions                map[string]string                  `json:"toolsVersions"` // local tools of this replication-manager host, from the clusters' detection
	Os                           string                             `json:"os"`
	OsUser                       *user.User                         `json:"osUser" swaggerignore:"true"`
	Arch                         string                             `json:"arch"`
	MemProfile                   string                             `json:"memprofile"`
	CpuProfile                   string                             `json:"cpuprofile"`
	Clusters                     map[string]*cluster.Cluster        `json:"-"`
	resourceManager              *cluster.ResourceManager           `json:"-"` // repman-side DBU authority (Epic #1776); created once, injected into every cluster; survives ServerMonitor recreation
	gatewayTraffic               *gatewayTraffic                    `json:"-"` // GWU collector state (#1872)
	PeerManager                  *peer.PeerManager                  `json:"-"`
	Partners                     []config.Partner                   `json:"partners"`
	marketplaceCatalogue         marketplaceCatalogueRef            `json:"-"` // the back-office's S3 and archive offers (LoadMarketplaceCatalogue)
	newsDelivered                newsFileRef                        `json:"-"` // the last valid news.json the back office delivered (loadNewsFromPull)
	newsRefused                  newsRefusalRef                     `json:"-"` // the delivered news.json refused, and why (GINF006)
	newsViewsState               newsViewsState                     `json:"-"` // the News view counts (news-views.json)
	assistantState               assistantState                     `json:"-"` // Vigie, the assistant (assistant.go)
	pullData                     pullDataState                      `json:"-"` // the plugin data the -pull repository links (server_pull_data.go)
	Partner                      config.Partner                     `json:"partner"`
	Agents                       []opensvc.Host                     `json:"agents"`
	UUID                         string                             `json:"uuid"`
	StartTime                    time.Time                          `json:"startTime"`
	Hostname                     string                             `json:"hostname"`
	Status                       string                             `json:"status"`
	SplitBrain                   bool                               `json:"splitBrain"`
	LoopTick                     int64                              `json:"loopTick"`
	ClusterList                  []string                           `json:"clusters"`
	ImmutableClusterList         []string                           `json:"-"`
	DeprecatedKeys               map[string]map[string]bool         `json:"-"`
	Tests                        []string                           `json:"tests"`
	Conf                         *config.Config                     `json:"config"`
	ImmuableFlagMaps             map[string]map[string]interface{}  `json:"-"`
	DynamicFlagMaps              map[string]map[string]interface{}  `json:"-"`
	DefaultFlagMap               map[string]interface{}             `json:"-"`
	StateMachine                 *state.StateMachine                `json:"stateMachine" groups:"web"`
	clusterHeartbeatTrackingLock sync.RWMutex                       `json:"-"`
	clusterHeartbeatTracking     map[string]clusterHeartbeatTracker `json:"-"`
	clustersReady                atomic.Bool                        `json:"-"` // set once every cluster's Init (ACL users loaded) is done: /api/login answers 503 before, never 401
	gitSyncBusy                  atomic.Bool                        `json:"-"`
	cloud18PullBusy              atomic.Bool                        `json:"-"`
	cloud18PullRetry             pullRetry                          `json:"-"` // the spacing of the -pull tries after a failure (server_git_pull_repair.go)
	peerHealthBusy               atomic.Bool                        `json:"-"`
	// sbHeartbeatFailUntil (unix seconds) severs the peer heartbeat both ways
	// to simulate this node being isolated from its peer — the server-level
	// leg of the split-brain simulator (cluster_splitbrain_simulator.go). Runtime state only.
	sbHeartbeatFailUntil atomic.Int64 `json:"-"`
	// peerAPIURL is the arbitration peer's API URL learned from its heartbeat
	// answer; kept when the peer stops answering, since that is when the DR
	// fallback matters. Written under the repman lock.
	peerAPIURL string `json:"-"`
	// standbyImport throttles the standby import of new clusters (server_standby_import.go).
	standbyImport standbyImportState `json:"-"`
	// arbPeerScheme remembers, per arbitration peer written without a scheme,
	// the scheme that answered (see HeartbeatPeerSplitBrain).
	arbPeerScheme sync.Map `json:"-"`
	// peerHeartbeatFailures holds, per peer, why its last heartbeat failed
	// (URL and error) for GWARN018; peerHeartbeatSameUID is set when a peer
	// answers with our own arbitration-external-unique-id (GWARN020). Both are
	// written under the repman lock during Heartbeat.
	peerHeartbeatFailures map[string]string `json:"-"`
	peerHeartbeatSameUID  bool              `json:"-"`
	// pullPluginRefused holds, per pulled plugin binary, the hash of the copy
	// whose signature check failed, so the same binary is neither verified nor
	// logged again at the next pull (#2233). Only syncPluginsFromPull uses it,
	// and the git manager runs one pull at a time.
	pullPluginRefused map[string]string `json:"-"`
	// pullPluginRefusedReason is why each of them was refused, shown as WARN0206 on every
	// cluster (cluster.SetPluginRefusals) while the pull holds the refused binary.
	pullPluginRefusedReason map[string]string `json:"-"`
	// pullPluginUnknownFamilyLogged names the pulled plugins of a family this binary does not
	// know whose skip was already logged once (pulledPluginFamilyUnknown). Only
	// syncPluginsFromPull uses it, one pull at a time.
	pullPluginUnknownFamilyLogged map[string]bool `json:"-"`
	// pullPluginKept names the refused pulled plugin files whose installed copy verifies: the
	// plugin runs from it, so the refusal is one instance-level GWARN033, not a WARN0206 on every
	// cluster. Written by syncPluginsFromPull, read by the tick (ProducePluginKeyStates) under
	// pullPluginStateMu.
	pullPluginStateMu sync.Mutex                    `json:"-"`
	pullPluginKept    map[string]pullPluginKeptFile `json:"-"`
	// pullPluginUnknownFamily names the pulled plugins of a family this binary does not know: they
	// start after an update of replication-manager (one instance-level GINF009). Written by
	// syncPluginsFromPull, read by the tick under pullPluginStateMu.
	pullPluginUnknownFamily []string `json:"-"`
	// pluginKeyCheck is the last check of the plugin signing public key (GWARN032), the tick's
	pluginKeyCheck pluginKeyCheck `json:"-"`
	// installedCopyChecks caches the signature check of installed plugin copies (GWARN033),
	// syncPluginsFromPull's
	installedCopyChecks map[string]installedCopyCheck `json:"-"`
	// secretsWithheld are the secrets the last saves of the instance's config files left out, by
	// file: they could not be encrypted (no key) and are never written in clear (GERR006, F9)
	secretsWithheld config.WithheldSecrets `json:"-"`
	// licensePullRefused is why the last license-pull was refused, kept as GWARN023 until
	// the next license-pull, and licensePullChecksum the checksum of the last package loaded
	// (#2309); licensePullMu guards both and runs one license-pull at a time.
	licensePullMu       sync.Mutex `json:"-"`
	licensePullRefused  string     `json:"-"`
	licensePullChecksum string     `json:"-"`
	// licence is what the instance last read of its licences (server/license.go, T34)
	licence licenceRead
	//Adding default flags from AddFlags
	CommandLineFlag []string `json:"-"`
	ConfigPathList  []string `json:"-"`
	// the /etc credential writer and its failures (server_etc_writer.go)
	etcCredentials etcCredentials
	// ReadOnlyCommand: the configuration load only reads (the decrypt command): InitConfig creates no
	// key, no directory and removes no legacy file. The command itself then removes the old *.reveal
	// output files (config.RemoveRevealFiles), on purpose.
	ReadOnlyCommand bool           `json:"-"`
	Logs            s18log.HttpLog `json:"logs"`
	GlobalLogs      s18log.HttpLog `json:"globalLogs"`
	// SecurityLogs and APIAccessLogs are the bounded in-memory rings of the instance's
	// Security Logs and Access Logs tabs (server/server_instance_logs.go); never encoded
	// with the monitor, read through /api/global/security-logs and /api/global/access-logs.
	SecurityLogs                *instanceLogRing            `json:"-"`
	APIAccessLogs               *instanceLogRing            `json:"-"`
	MonitorType                 map[string]string           `json:"monitorType"`
	ServicePlans                []config.ServicePlan        `json:"servicePlans"`
	ServiceOrchestrators        []config.ConfigVariableType `json:"serviceOrchestrators"`
	ServiceAcl                  []config.Grant              `json:"serviceAcl"`
	ServiceRoles                []config.Role               `json:"serviceRoles"`
	ServiceRepos                []config.DockerRepo         `json:"serviceRepos"`
	ServiceTarballs             []config.Tarball            `json:"serviceTarballs"`
	ServiceTemplates            []string                    `json:"serviceTemplates"`
	ServiceFS                   map[string]bool             `json:"serviceFS"`
	ServiceVM                   map[string]bool             `json:"serviceVM"`
	ServiceDisk                 map[string]string           `json:"serviceDisk"`
	ServicePool                 map[string]bool             `json:"servicePool"`
	ServiceSSLMode              map[string]bool             `json:"serviceSslMode"`
	BackupLogicalList           map[string]bool             `json:"backupLogicalList"`
	BackupPhysicalList          map[string]bool             `json:"backupPhysicalList"`
	BackupBinlogList            map[string]bool             `json:"backupBinlogList"`
	BinlogParseList             map[string]bool             `json:"binlogParseList"`
	GraphiteTemplateList        map[string]bool             `json:"graphiteTemplateList"`
	ServerScopeList             map[string]bool             `json:"-"`
	currentCluster              *cluster.Cluster            `json:"-"`
	serverGlobals               *cluster.ServerGlobals      `json:"-"`
	IsGlobalIntervention        bool                        `json:"isGlobalIntervention"`
	IsGlobalInterventionPending bool                        `json:"isGlobalInterventionPending"`
	GlobalInterventionEntry     *cluster.InterventionEntry  `json:"globalInterventionEntry,omitempty"`
	ActiveInterventionCount     int                         `json:"activeInterventionCount"`
	Cloud18LoginState           string                      `json:"cloud18LoginState"` // the Cloud18 login (#2159): none, registered, connected, refused; "" Cloud18 off
	UserAuthTry                 sync.Map                    `json:"-"`
	apiTokens                   apiTokenStoreState          // user-issued API tokens store (api_token.go)
	ViperConfig                 *viper.Viper                `json:"-"`
	tlog                        s18log.TermLog
	termlength                  int
	exitMsg                     string
	exit                        atomic.Bool
	cloud18GitRotating          atomic.Bool       // a rotation of the Cloud18 project tokens runs (#2159)
	cloud18PasswordRefused      atomic.Bool       // GitLab refused the password of an instance registered with it (#2159)
	cloud18Rereg                cloud18Rereg      // the automatic re-registration when GitLab refuses the git token (GWARN022 when a person is needed)
	meetAuthRequired            meetAuthState     // GitLab accounts whose support chat login waits on a person (GWARN028, server_meet_state.go)
	regtestReportAuth           regtestReportAuth // the token of the regtest results report and why the last report failed (GWARN030, regtest_report_auth.go)
	cloud18Pull                 cloud18PullState  // the back office's answer, pull repository cloud18.toml (#2159)
	isStarted                   bool
	// Confs holds every cluster's full config, used only INTERNALLY (config build,
	// reload, delete). It is never read from the wire — the dashboard and CLI don't
	// reference it — yet json.Marshal(repman) shipped it in /api/monitor at 312 KB (66%
	// of a 463 KB payload), unredacted secrets and all. json:"-" keeps it internal (like
	// VersionConfs). Per-cluster config still comes from /api/clusters/{name}.
	Confs map[string]config.Config `json:"-"`
	// Peer-network freshness, surfaced in the Clusters Peer view. Push/Pull are stamped
	// by the ConfigManager worker (the real sync path) via SetSyncStampHook — NOT by any
	// server-side helper, which would sit on a dead path.
	LastConfigGitPush      time.Time                      `json:"lastConfigGitPush"` // last successful config push to the BO git
	LastConfigGitPull      time.Time                      `json:"lastConfigGitPull"` // last successful config pull from the BO git
	LastPeerLookup         time.Time                      `json:"lastPeerLookup"`    // last remote peer-cluster catalog refresh (peer.json pull)
	VersionConfs           map[string]*config.ConfVersion `json:"-"`
	grpcServer             *grpc.Server                   `json:"-"`
	grpcWrapped            *grpcweb.WrappedGrpcServer     `json:"-"`
	mcpServer              *repmanmcp.MCPServer           `json:"-"`
	mcpMutex               sync.Mutex                     `json:"-"`
	httpServer             *http.Server                   `json:"-"`
	apiServer              *http.Server                   `json:"-"`
	V3Up                   chan bool                      `json:"-"`
	v3Config               Repmanv3Config                 `json:"-"`
	cloud18CheckSum        hash.Hash                      `json:"-"`
	RegStatus              RegistrationStatus             `json:"-"`
	clog                   *clog.Logger                   `json:"-"`
	cApiLog                *clog.Logger                   `json:"-"`
	Logrus                 *log.Logger                    `json:"-"`
	ApiLogAdapter          *ApiLogAdapter                 `json:"-"`
	lastReportedStatus     string                         `json:"-"`
	lastReportedSplitBrain bool                           `json:"-"`
	IsSavingConfig         bool                           `json:"isSavingConfig"`
	HasSavingConfigQueue   bool                           `json:"hasSavingConfigQueue"`
	IsGitPull              bool                           `json:"isGitPull"`
	IsGitPush              bool                           `json:"isGitPush"`
	GitPushLock            sync.Mutex                     `json:"-"`
	// runtimeClusterStartMu serializes the runtime cluster-start paths that
	// mutate shared server state (repman.currentCluster, repman.Clusters) —
	// currently AddCluster(), FetchDynamicClustersFromGit(), and the
	// auto-discovery start path inside PullCloud18Configs(). See
	// doc/implementation/server/DYNAMIC_CLUSTER_GIT_IMPORT_PLAN.md.
	runtimeClusterStartMu sync.Mutex             `json:"-"`
	gatewayMu             sync.Map               `json:"-"`
	IsNeedGitPush         bool                   `json:"-"`
	IsNeedConfigSave      bool                   `json:"-"` // event flag: Save() sets it, the config-sync gate consumes it and runs SaveCallBack
	CanConnectVault       bool                   `json:"canConnectVault"`
	IsExportPush          bool                   `json:"-"`
	globalScheduler       *cron.Cron             `json:"-"`
	CheckSumConfig        map[string]hash.Hash   `json:"-"`
	Mailer                *mailer.Mailer         `json:"-"`
	IsHttpListenerReady   bool                   `json:"-"`
	IsApiListenerReady    bool                   `json:"-"`
	Terms                 []byte                 `json:"-"` //Will be fetched by /api/terms later to prevent excessive data
	TermsDT               time.Time              `json:"termsDT"`
	ModTimes              map[string]time.Time   `json:"-"`
	SessionManager        *tty.SessionManager    `json:"-"`
	ConfigManager         *manager.ConfigManager `json:"-"`
	MeetUserID            string                 `json:"-"`
	LoginUpgradeStore     *LoginUpgradeStore     `json:"-"`
	LoginUpgradeInitOnce  sync.Once              `json:"-"`
	DiskStatManager       *misc.DiskStatManager  `json:"-"`
	OpenSVCStats          atomic.Value           `json:"-"`
	inFetchOpenSVCStats   bool                   `json:"-"`
	MessageChan           chan sharedlog.Message `json:"-"`
	fileHook              log.Hook
	// SecurityLogrus is a dedicated logger that writes security events to
	// security.log (path derived from log-file by inserting "-security" before
	// the extension). Nil when log-file is not configured.
	SecurityLogrus *log.Logger `json:"-"`
	// WorkloadLogrus is a dedicated logger that writes workload/performance spike
	// events to workload.log (path derived from log-file by inserting "-workload"
	// before the extension). Nil when log-file is not configured.
	WorkloadLogrus *log.Logger `json:"-"`
	// SchemaLogrus is a dedicated logger that writes schema advisory events to
	// schema.log (path derived from log-file by inserting "-schema" before
	// the extension). Nil when log-file is not configured.
	SchemaLogrus *log.Logger `json:"-"`
	// MaintenanceLogrus is a dedicated logger that writes planned-operations events
	// (backup, SST, task execution, purge, orchestrator) to maintenance.log.
	// Nil when log-file is not configured.
	MaintenanceLogrus                                *log.Logger `json:"-"`
	repmanv3.UnimplementedClusterPublicServiceServer `json:"-"`
	repmanv3.UnimplementedClusterServiceServer       `json:"-"`
	sync.Mutex

	// DefaultOrchestrator is the orchestrator a cluster created without a choice deploys on
	// (defaultOrchestrator, #2657): the new cluster dialog preselects it
	DefaultOrchestrator string `json:"defaultOrchestrator"`
}

const (
	ConstMonitorActif   string = "A"
	ConstMonitorStandby string = "S"
)

const ConfigMergeInactive string = "monitoring-merge-config-on-start is inactive"

type authTry struct {
	User string    `json:"username"`
	Try  int       `json:"try"`
	Time time.Time `json:"time"`
}

// Unused in server still used in client cmd line
type Settings struct {
	Enterprise          string   `json:"enterprise"`
	Interactive         string   `json:"interactive"`
	FailoverCtr         string   `json:"failoverctr"`
	MaxDelay            string   `json:"maxdelay"`
	Faillimit           string   `json:"faillimit"`
	LastFailover        string   `json:"lastfailover"`
	MonHearbeats        string   `json:"monheartbeats"`
	Uptime              string   `json:"uptime"`
	UptimeFailable      string   `json:"uptimefailable"`
	UptimeSemiSync      string   `json:"uptimesemisync"`
	RplChecks           string   `json:"rplchecks"`
	FailSync            string   `json:"failsync"`
	SwitchSync          string   `json:"switchsync"`
	Verbose             string   `json:"verbose"`
	Rejoin              string   `json:"rejoin"`
	RejoinBackupBinlog  string   `json:"rejoinbackupbinlog"`
	RejoinSemiSync      string   `json:"rejoinsemisync"`
	RejoinFlashback     string   `json:"rejoinflashback"`
	RejoinUnsafe        string   `json:"rejoinunsafe"`
	RejoinDump          string   `json:"rejoindump"`
	RejoinPseudoGTID    string   `json:"rejoinpseudogtid"`
	Test                string   `json:"test"`
	Heartbeat           string   `json:"heartbeat"`
	Status              string   `json:"runstatus"`
	IsActive            string   `json:"isactive"`
	ConfGroup           string   `json:"confgroup"`
	MonitoringTicker    string   `json:"monitoringticker"`
	FailResetTime       string   `json:"failresettime"`
	ToSessionEnd        string   `json:"tosessionend"`
	HttpAuth            string   `json:"httpauth"`
	HttpBootstrapButton string   `json:"httpbootstrapbutton"`
	GraphiteMetrics     string   `json:"graphitemetrics"`
	Clusters            []string `json:"clusters"`
	RegTests            []string `json:"regtests"`
	Topology            string   `json:"topology"`
	Version             string   `json:"version"`
	DBTags              []string `json:"databasetags"`
	ProxyTags           []string `json:"proxytags"`
	//	Scheduler           []cron.Entry `json:"scheduler"`
}

// A Heartbeat returns a quick overview of the cluster status
//
// swagger:response heartbeat
type HeartbeatResponse struct {
	// Heartbeat message
	// in: body
	Body Heartbeat
}

type Heartbeat struct {
	UUID      string    `json:"uuid"`
	StartTime time.Time `json:"startTime"`
	Secret    string    `json:"secret,omitempty"`
	Cluster   string    `json:"cluster"`
	Master    string    `json:"master"`
	UID       int       `json:"id"`
	Status    string    `json:"status"`
	Hosts     int       `json:"hosts"`
	Failed    int       `json:"failed"`
	// APIURL is the answering instance's API URL, the one it writes as
	// REPLICATION_MANAGER_URL: its peer offers it to init containers as the DR
	// fallback (REPLICATION_MANAGER_URL_DR).
	APIURL string `json:"apiUrl,omitempty"`
	// ArbitrationUnlocked is the release line on which arbitration is unlocked on the answering
	// instance (T34): a peer of the same pair on that line records the unlock too, with
	// ArbitrationProof, so a standby that lost its registration before it could record one (#2528)
	// is never locked out of the pair's arbitration.
	ArbitrationUnlocked string `json:"arbitrationUnlocked,omitempty"`
	// ArbitrationProof comes with ArbitrationUnlocked when the requester sent a challenge: the answering
	// instance's proof that it belongs to the pair (arbitrationUnlockProof).
	ArbitrationProof string `json:"arbitrationProof,omitempty"`
}

// String formats a heartbeat for a log line: every field, the secret masked (F10). fmt uses it for %v,
// %+v and %s, GoString for %#v.
func (h Heartbeat) String() string {
	type fields Heartbeat // the same fields, without these methods
	f := fields(h)
	if f.Secret != "" {
		f.Secret = "<redacted>"
	}
	return fmt.Sprintf("%+v", f)
}

// GoString is String for %#v.
func (h Heartbeat) GoString() string { return h.String() }

var confs = make(map[string]config.Config)

var cfgGroup string
var cfgGroupIndex int

func (repman *ReplicationManager) SetDefaultFlags(v *viper.Viper) {

	repman.DefaultFlagMap = make(map[string]interface{})
	for _, f := range v.AllKeys() {
		repman.DefaultFlagMap[f] = v.Get(f)
		//	fmt.Printf("%s %v \n", f, v.Get(f))
	}

	// CheckSumConfig is written by every config-save path (SaveDynamic, SaveImmutable,
	// Overwrite, ReloadTerms). Allocate it here — at the earliest startup init, before
	// InitConfig and therefore before any save, however early (e.g. the subscription-plan
	// sync at the tail of InitConfig) — so no writer can ever hit a nil map. Guarded so
	// the repeated SetDefaultFlags calls (secret-store setup) don't reset live checksums.
	if repman.CheckSumConfig == nil {
		repman.CheckSumConfig = make(map[string]hash.Hash)
	}

	/*flags.VisitAll(func(f *pflag.Flag) {
		fmt.Printf("%s,%v", f.Name, f.Value)
		repman.DefaultFlagMapBis[f.Name] = f.Value
	})*/

}

func (repman *ReplicationManager) AddFlags(flags *pflag.FlagSet, conf *config.Config, isClient bool) {
	flags.IntVar(&conf.TokenTimeout, "api-token-timeout", 48, "Timespan of API Token before expired in hour")
	flags.IntVar(&conf.APISecretLoginTokenTimeout, "api-secret-login-token-timeout", 15, "Lifetime in minutes of the token a one-time job login (secret-login) returns; the jobs script logs in again before it expires")
	flags.IntVar(&conf.APISecretLoginWindow, "api-secret-login-window", 300, "Seconds a one-time job body is accepted around its timestamp (clock skew between a database server and replication-manager); its nonce is refused if seen within twice that")
	flags.BoolVar(&conf.APISecretReveal, "api-secret-reveal", true, "Mail a password as a one-time link (<api-public-url>/reveal), never in the mail: the new password of a rotated user whose login is an email, and the credentials mails. Off: a rotated password is shown once to who rotated it, and the credentials mails are not sent")
	flags.IntVar(&conf.APISecretRevealExpireHours, "api-secret-reveal-expire-hours", 24, "Hours a one-time password link stays valid when not opened")
	flags.BoolVar(&conf.APISecretRevealAdminLogin, "api-secret-reveal-admin-login", true, "Let the instance's sysops and extsysops signed in with Cloud18 receive the local admin login as a one-time link mailed to their own Cloud18 email, opened only in their own session (needs api-secret-reveal). Off: the button and its API are refused")
	flags.IntVar(&conf.APISecretRevealAdminLoginExpireMinutes, "api-secret-reveal-admin-login-expire-minutes", 15, "Minutes a one-time admin login link stays valid when not opened")
	flags.IntVar(&conf.APISecretRevealAdminLoginMaxPerHour, "api-secret-reveal-admin-login-max-per-hour", 5, "One-time admin login links a person can ask for in an hour")
	flags.BoolVar(&conf.APIUserTokens, "api-user-tokens", true, "Let users issue API tokens for themselves (bearer tokens narrowed to a subset of their grants and a cluster scope, stored encrypted in monitoring-datadir/api-tokens.json)")
	flags.IntVar(&conf.APIUserTokensDefaultExpireDays, "api-user-tokens-default-expire-days", 120, "Default lifetime in days of a user-issued API token (0 = never expires)")
	// 0 = never expires; issueAppAPIToken passes it to the token form as -1 (the form reads 0 as the user default)
	flags.IntVar(&conf.AppAPITokenExpireDays, "app-api-token-expire-days", 1825, "Lifetime in days of the API token minted for an app whose template references {{app.api.token}}, renewed at provision when under 90 days remain, 0 = never")

	var usr string
	if repman != nil && repman.OsUser != nil {
		usr = repman.OsUser.Username
	}
	flags.StringVar(&conf.MonitoringSystemUser, "user", "", "OS User for running repman")
	if WithTarball == "ON" {
		flags.StringVar(&conf.BaseDir, "monitoring-basedir", "/usr/local/replication-manager", "Path to a basedir where data and share sub directory can be found")
		flags.StringVar(&conf.WorkingDir, "monitoring-datadir", "/usr/local/replication-manager/data", "Path to write temporary and persistent files")
		flags.StringVar(&conf.ConfDir, "monitoring-confdir", "/usr/local/replication-manager/etc", "Path to a config directory")
		flags.StringVar(&conf.ShareDir, "monitoring-sharedir", "/usr/local/replication-manager/share", "Path to share files")
		flags.StringVar(&conf.ConfDirExtra, "monitoring-confdir-extra", "/usr/local/replication-manager/etc", "Path to an extra writable config directory default to user home directory ./.config/replication-manager")
		flags.StringVar(&conf.ConfDirBackup, "monitoring-confdir-backup", "/usr/local/replication-manager/etc/recover", "Path to abackup config directory default to user home directory ./.config/replication-manager/recover")

	} else if WithEmbed == "ON" {
		flags.StringVar(&conf.BaseDir, "monitoring-basedir", repman.OsUser.HomeDir+"/replication-manager", "Path to a basedir where data and share sub directory can be found")
		flags.StringVar(&conf.WorkingDir, "monitoring-datadir", repman.OsUser.HomeDir+"/replication-manager/data", "Path to write temporary and persistent files")
		flags.StringVar(&conf.ConfDir, "monitoring-confdir", repman.OsUser.HomeDir+"/.config/replication-manager", "Path to a config directory")
		flags.StringVar(&conf.ShareDir, "monitoring-sharedir", repman.OsUser.HomeDir+"/replication-manager/share", "Path to share files")
		flags.StringVar(&conf.ConfDirExtra, "monitoring-confdir-extra", repman.OsUser.HomeDir+"/.config/replication-manager", "Path to an extra writable config directory default to user home directory ./.config/replication-manager")
		flags.StringVar(&conf.ConfDirBackup, "monitoring-confdir-backup", repman.OsUser.HomeDir+"/.config/replication-manager/recover", "Path to backup writable config directory default to user home directory ./.config/replication-manager/recover")

	} else { //package
		flags.StringVar(&conf.BaseDir, "monitoring-basedir", "system", "Path to a basedir where a data and share directory can be found")
		flags.StringVar(&conf.WorkingDir, "monitoring-datadir", "/var/lib/replication-manager", "Path to write temporary and persistent files")
		flags.StringVar(&conf.ConfDir, "monitoring-confdir", "/etc/replication-manager", "Path to a config directory")
		if runtime.GOOS == "darwin" {
			flags.StringVar(&conf.ShareDir, "monitoring-sharedir", "/opt/replication-manager/share", "Path to share files")
		} else {
			flags.StringVar(&conf.ShareDir, "monitoring-sharedir", "/usr/share/replication-manager", "Path to share files")
		}
		ExpectedUser, err := user.Lookup(usr)
		if err == nil {
			flags.StringVar(&conf.ConfDirExtra, "monitoring-confdir-extra", ExpectedUser.HomeDir+"/.config/replication-manager", "Path to an extra writable config directory default to user home directory ./.config/replication-manager")
			flags.StringVar(&conf.ConfDirBackup, "monitoring-confdir-backup", ExpectedUser.HomeDir+"/.config/replication-manager/recover", "Path to an extra writable config directory default to user home directory ./.config/replication-manager/recover")
		} else {
			flags.StringVar(&conf.ConfDirExtra, "monitoring-confdir-extra", "", "Path to an extra writable config directory default to user home directory ./.config/replication-manager")
			flags.StringVar(&conf.ConfDirBackup, "monitoring-confdir-backup", "", "Path to an extra writable config directory default to user home directory ./.config/replication-manager/recover")
		}
	}

	flags.StringVar(&conf.PluginSigningPublicKey, "plugin-signing-public-key", conf.ShareDir+"/plugins/plugin-signing.pub", "Path to the Ed25519 public key used to verify external log plugin binaries (leave empty to skip verification)")
	flags.StringVar(&conf.PluginUpgrade, "plugin-upgrade", config.PluginUpgradeAuto, "Plugins: when a plugin running as a process takes a new build of its binary delivered by the pull sync: auto, it restarts on it at once (cleanly at its checkpoint, once no load, rebuild or restore would be lost); restart, at its next restart (a crash, a config change, a stop and start); request (planned), when the operator asks for it. A plugin run at each check takes a new build at its next run")

	// Important flags for monitoring
	flags.BoolVar(&conf.ConfRewrite, "monitoring-save-config", true, "Save configuration changes to <monitoring-datadir>/<cluster_name> ")
	flags.BoolVar(&conf.ConfRestoreOnStart, "monitoring-restore-config-on-start", false, "Wipe working directory and restore config")
	flags.BoolVar(&conf.MonitoringMergeConfigOnStart, "monitoring-merge-config-on-start", false, "Merge configuration changes to source config.toml file (/etc or other source location) ")
	flags.BoolVar(&conf.MonitoringEtcCredentialWriter, "monitoring-etc-credential-writer", true, "After a rotation of a server credential set in a configuration file under /etc (api-credentials, SMTP, GitLab passwords...), write the new value there too, through a child process started as root before the privilege drop, so the file never keeps a banned password. Read at the start: off, no child is started")
	flags.BoolVar(&conf.MonitoringSecretVersioning, "monitoring-secret-versioning", true, "Keep the versions of the cluster's secrets (database and proxy credentials, app secrets), encrypted, in the cluster's local file: a change or rotation becomes a version (needs the encryption key)")
	flags.BoolVar(&conf.MonitoringSecretVersioningAutoPrune, "monitoring-secret-versioning-auto-prune", false, "Automatically prune tracked secret versions during reconciliation")
	flags.IntVar(&conf.MonitoringSecretVersioningKeepLast, "monitoring-secret-versioning-keep-last", 0, "Keep only the last N versions per secret key when auto-prune is enabled (0 = unlimited)")
	flags.Int64Var(&conf.MonitoringTicker, "monitoring-ticker", 2, "Monitoring interval in seconds")
	flags.BoolVar(&conf.MonitoringResolveServerIP, "monitoring-resolve-server-ip", true, "Re-resolve a database server's hostname to an IP on every reconnect after an outage, keeping ServerMonitor.IP current for haproxy-mode=externalcheck/runtimeapi and other IP-based lookups (e.g. every pod restart on Kubernetes, where addresses are not stable like they typically are on OpenSVC/Docker). Only triggers on a down-to-up transition, not every tick. Disable to skip this DNS lookup entirely")

	flags.BoolVar(&conf.MonitorWriteHeartbeat, "monitoring-write-heartbeat", false, "Inject heartbeat into proxy or via external vip")
	flags.StringVar(&conf.MonitorWriteHeartbeatCredential, "monitoring-write-heartbeat-credential", "", "Database user:password to inject traffic into proxy or via external vip")
	flags.BoolVar(&conf.MonitorVariableDiff, "monitoring-variable-diff", true, "Monitor variable difference beetween nodes")
	flags.BoolVar(&conf.MonitorVariableChange, "monitoring-variable-change", false, "Monitor variable changes over time on each server")
	flags.StringVar(&conf.MonitorVariableChangeScript, "monitoring-variable-change-script", "", "Script called when a variable changes on a server")
	flags.StringVar(&conf.MonitorVariableChangeIgnore, "monitoring-variable-change-ignore", "GTID_BINLOG_POS,GTID_BINLOG_STATE,GTID_CURRENT_POS,GTID_SLAVE_POS,GTID_PURGED,GTID_EXECUTED,TIMESTAMP,IN_TRANSACTION,ERROR_COUNT,WARNING_COUNT,LAST_INSERT_ID,IDENTITY,INSERT_ID,PSEUDO_THREAD_ID,RAND_SEED1,RAND_SEED2,CHARACTER_SET_DATABASE,COLLATION_DATABASE", "Comma-separated list of variable names to ignore in temporal change detection. Merged with auto-detected variables from GLOBAL_VALUE_ORIGIN on MariaDB 10.1+")
	flags.BoolVar(&conf.MonitorPFS, "monitoring-performance-schema", true, "Monitor performance schema")
	flags.IntVar(&conf.MonitorPFSSnapshotRetentionDays, "monitoring-pfs-snapshot-retention-days", 2, "Days of hourly PFS query snapshot files (log_pfs_queries_*.jsonl) to keep for the Schema Graph time-series; older files are always pruned (repman-side housekeeping)")
	flags.BoolVar(&conf.MonitorPFSInstruments, "monitoring-performance-schema-instruments", true, "Monitor performance schema instruments")
	flags.BoolVar(&conf.MonitorPFSMutex, "monitoring-performance-schema-mutex", true, "Monitor mutex metrics")
	flags.BoolVar(&conf.MonitorPFSLatch, "monitoring-performance-schema-latch", true, "Monitor Latch metrics")
	flags.BoolVar(&conf.MonitorPFSMemory, "monitoring-performance-schema-memory", true, "Monitor Performance Schema memory used")
	flags.BoolVar(&conf.MonitorPFSQueries, "monitoring-performance-schema-queries", false, "Enable periodic PFS digest snapshot: flush and log all query templates with sample SQL at each period")
	flags.IntVar(&conf.MonitorPFSQueriesPeriod, "monitoring-performance-schema-queries-period", 1, "Period in hours between PFS digest snapshot flushes (requires monitoring-performance-schema-queries=true)")
	flags.IntVar(&conf.MonitorPFSQueriesInterval, "monitoring-performance-schema-queries-interval", 30, "Live PFS digest capture ticker interval in monitoring ticks, 0=disabled (throttles the GUI Top-Queries refresh instead of running it every tick)")
	flags.BoolVar(&conf.MonitorPFSQueriesExplain, "monitoring-performance-schema-queries-explain", false, "Run EXPLAIN for each new query template captured during a PFS snapshot and persist the plan to disk")
	flags.IntVar(&conf.MonitorPFSQueriesExplainDelay, "monitoring-performance-schema-queries-explain-delay", 200, "Milliseconds to sleep between consecutive EXPLAIN calls during a snapshot (0 = no delay)")
	flags.IntVar(&conf.MonitorPFSQueriesExplainPurgePeriod, "monitoring-performance-schema-queries-explain-purge-period", 30, "Age in days after which a cached explain plan is evicted from memory and disk (0 = never purge)")
	flags.BoolVar(&conf.MonitorInnoDBStatus, "monitoring-innodb-status", true, "Monitor innodb status")
	flags.StringVar(&conf.MonitorIgnoreErrors, "monitoring-ignore-errors", "", "Comma separated list of error or warning to ignore")
	flags.BoolVar(&conf.MonitorSchemaChange, "monitoring-schema-change", true, "Monitor schema change")
	flags.BoolVar(&conf.MonitorSchemaScheduler, "monitoring-schema-scheduler", true, "Cron format schedule for schema monitoring")
	flags.StringVar(&conf.MonitorSchemaSchedulerCron, "monitoring-schema-scheduler-cron", "0 17 2 * * *", "Cron format schedule for schema monitoring, using 6 space-separated fields")
	flags.BoolVar(&conf.MonitorChecksumScheduler, "monitoring-checksum-scheduler", false, "Cron format schedule for checksum all tables")
	flags.StringVar(&conf.MonitorChecksumSchedulerCron, "monitoring-checksum-scheduler-cron", "0 42 3 * * 5", "Cron format schedule for checksum all tables, using 6 space-separated fields")
	flags.BoolVar(&conf.MonitorSchemaColumns, "monitoring-schema-columns", true, "Monitor schema columns changes")
	flags.BoolVar(&conf.MonitorSchemaIndexes, "monitoring-schema-indexes", true, "Monitor schema indexes changes")
	flags.BoolVar(&conf.MonitorSchemaEvents, "monitoring-schema-events", true, "Monitor scheduled database events (MySQL/MariaDB EVENT) changes: compare their definition checksum, definer and status between master and replicas")
	flags.IntVar(&conf.MonitorSchemaEventsPageSize, "monitoring-schema-events-page-size", dbhelper.DefaultEventChecksumPageSize, "Scheduled database event rows per schema scan query (0 or less uses 1000; values above 10000 are capped)")
	flags.IntVar(&conf.MonitorSchemaEventsMax, "monitoring-schema-events-max", dbhelper.DefaultEventChecksumMaxEvents, "Maximum scheduled database events retained per server for schema drift detection (1 to 10000; over-limit servers are unavailable and not compared)")
	flags.BoolVar(&conf.MonitorSchemaOnReplicas, "monitoring-schema-on-replicas", true, "Also monitor schema changes on replicas")
	flags.StringVar(&conf.MonitorSchemaIgnoreTables, "monitoring-schema-ignore-tables", "", "Comma separated list of tables to ignore for schema change monitoring. Use db_name.table_name pattern")
	flags.StringVar(&conf.MonitorChecksumIgnoreTables, "monitoring-checksum-ignore-tables", "replication_manager_schema.jobs,replication_manager_schema.table_checksum", "Comma separated list of tables to ignore for data checksum monitoring. Use db_name.table_name pattern")
	flags.StringVar(&conf.MonitorSchemaChangeScript, "monitoring-schema-change-script", "", "Monitor schema change external script")
	flags.StringVar(&conf.MonitoringAddMonitorScript, "monitoring-add-monitor-script", "", "Script run before a database, proxy or app monitor is added (argv: cluster, type, name, version, units; env REPMAN_MONITOR_*, REPMAN_RESOURCE_*); a non-zero exit refuses the add, its first output line is the reason")
	flags.StringVar(&conf.MonitoringDropMonitorScript, "monitoring-drop-monitor-script", "", "Script run after a database, proxy or app monitor is dropped, same contract as monitoring-add-monitor-script, informative only")
	flags.StringVar(&conf.MonitoringSSLCert, "monitoring-ssl-cert", "", "HTTPS & API TLS certificate")
	flags.StringVar(&conf.MonitoringSSLKey, "monitoring-ssl-key", "", "HTTPS & API TLS key")
	flags.StringVar(&conf.MonitoringKeyPath, "monitoring-key-path", "/etc/replication-manager/.replication-manager.key", "Encryption key file path")
	flags.BoolVar(&conf.MonitoringKeyPathGitOverwrite, "monitoring-key-path-git-overwrite", false, "Force overwrite old secret key in git repo")
	flags.BoolVar(&conf.MonitorQueries, "monitoring-queries", true, "Monitor long queries")
	flags.BoolVar(&conf.MonitorPlugins, "monitoring-plugins", true, "Monitor installed plugins")
	flags.IntVar(&conf.MonitorLongQueryTime, "monitoring-long-query-time", 10000, "Long query time in ms")
	flags.BoolVar(&conf.MonitorQueryRules, "monitoring-query-rules", true, "Monitor query routing from proxies")
	flags.StringVar(&conf.MonitorLongQueryScript, "monitoring-long-query-script", "", "long query time external script")
	flags.BoolVar(&conf.MonitorLongQueryWithTable, "monitoring-long-query-with-table", false, "Use log_type table to fetch slow queries")
	flags.BoolVar(&conf.MonitorLongQueryWithProcess, "monitoring-long-query-with-process", true, "Use processlist to fetch slow queries")
	flags.IntVar(&conf.MonitorLongQueryLogLength, "monitoring-long-query-log-length", 200, "Number of slow queries to keep in monitor")
	flags.IntVar(&conf.MonitorErrorLogLength, "monitoring-error-log-length", 20, "Number of error log line to keep in monitor")
	flags.IntVar(&conf.MonitorSqlErrorLogLength, "monitoring-sql-error-log-length", 20, "Number of sql error log line to keep in monitor")
	flags.IntVar(&conf.MonitorAuditLogLength, "monitoring-audit-log-length", 20, "Number of audit log line to keep in monitor")
	flags.IntVar(&conf.MonitorBinlogEventLogLength, "monitoring-binlog-event-log-length", 200, "Number of binlog QUERY events to keep for security plugin inspection")
	flags.BoolVar(&conf.MonitorScheduler, "monitoring-scheduler", false, "Enable internal scheduler")
	flags.BoolVar(&conf.MonitorCheckGrants, "monitoring-check-grants", true, "Check grants for replication and monitoring users, it use DNS Lookup")
	flags.BoolVar(&conf.MonitorPause, "monitoring-pause", false, "Disable monitoring")
	flags.BoolVar(&conf.MonitorGlobalHeartbeatSupervision, "monitoring-global-heartbeat-supervision", true, "Enable global heartbeat supervision for stalled cluster detection")
	flags.IntVar(&conf.MonitorGlobalHeartbeatStallThreshold, "monitoring-global-heartbeat-stall-threshold", defaultMonitorGlobalHeartbeatStallThreshold, "Number of stalled heartbeat cycles before opening global warning")
	flags.BoolVar(&conf.MonitorProcessList, "monitoring-processlist", true, "Enable capture monitoring-processlist-limit longuest queries or trx via processlist")
	flags.StringVar(&conf.MonitorProcessListLimit, "monitoring-processlist-limit", "50", " limit impact on monitoring bandwidth")
	flags.BoolVar(&conf.MonitorProcessListInactive, "monitoring-processlist-inactive", false, " Show innactive transactions or queries in process")
	flags.BoolVar(&conf.MonitorProcessListTransactions, "monitoring-processlist-transactions", false, "Report queries or transcations in process")
	flags.BoolVar(&conf.MonitorProcessListInformationSchema, "monitoring-processlist-information-schema", true, "Use Information instead SHOW FULL PROCESSLIST")
	flags.IntVar(&conf.MonitorProcessListQueryLength, "monitoring-processlist-query-length", 16384, "Maximum query text length to capture from processlist and PFS digest sample queries")
	flags.StringVar(&conf.MonitorAddress, "monitoring-address", "localhost", "How to contact this monitoring")
	flags.StringVar(&conf.MonitorTenant, "monitoring-tenant", "default", "Can be use to store multi tenant identifier")
	flags.Int64Var(&conf.MonitorWaitRetry, "monitoring-wait-retry", 60, "Retry this number of time before giving up state transition <999999")
	flags.IntVar(&conf.MonitoringQueryTimeout, "monitoring-query-timeout", 2000, "Timeout for querying monitor in ms")
	flags.IntVar(&conf.MonitorSchemaScanTimeout, "monitoring-schema-scan-timeout", 30, "Timeout for schema metadata scans in seconds")
	flags.StringVar(&conf.MonitoringOpenStateScript, "monitoring-open-state-script", "", "Script trigger on open state")
	flags.StringVar(&conf.MonitoringCloseStateScript, "monitoring-close-state-script", "", "Script trigger on close state")
	flags.IntVar(&conf.SSTWaitRetryDelay, "sst-wait-retry-delay", 15, "Wait time in seconds before retrying SST job check")
	flags.IntVar(&conf.SSTWaitMaxLoop, "sst-wait-max-loop", 10, "Maximum number of retry loops for SST job waiting")
	flags.BoolVar(&conf.MonitorCapture, "monitoring-capture", true, "Enable capture on error for 5 monitor loops")
	flags.StringVar(&conf.MonitorCaptureTrigger, "monitoring-capture-trigger", "ERR00076,ERR00041", "List of errno triggering capture mode")
	flags.IntVar(&conf.MonitorCaptureFileKeep, "monitoring-capture-file-keep", 5, "Purge capture file keep that number of them")
	flags.StringVar(&conf.MonitoringAlertTrigger, "monitoring-alert-trigger", "ERR00027,ERR00042,ERR00087,ERR00002,WARN0023,WARN0100,WARN0115,WARN0116,WARN0139,WARN0140,WARN0141,WARN0172,WARN0173", "List of errno triggering an alert to be send")

	flags.BoolVar(&conf.LogSQLInMonitoring, "log-sql-in-monitoring", false, "Log SQL queries send to servers in monitoring")
	flags.IntVar(&conf.LogSQLLevel, "log-level-sql", 2, "Log SQL Level")

	flags.BoolVar(&conf.LogHeartbeat, "log-heartbeat", true, "Log Heartbeat")
	flags.IntVar(&conf.LogHeartbeatLevel, "log-level-heartbeat", 1, "Log Heartbeat Level")

	flags.BoolVar(&conf.LogArbitration, "log-arbitration", true, "Log cluster-level arbitration (split brain elections)")
	flags.IntVar(&conf.LogArbitrationLevel, "log-level-arbitration", 1, "Log arbitration level")

	flags.BoolVar(&conf.LogWriterElection, "log-writer-election", true, "Log writer election")
	flags.IntVar(&conf.LogWriterElectionLevel, "log-level-writer-election", 1, "Log writer election Level")

	flags.BoolVar(&conf.LogBinlogPurge, "log-binlog-purge", false, "Log Binlog Purge")
	flags.IntVar(&conf.LogBinlogPurgeLevel, "log-level-binlog-purge", 1, "Log Binlog Purge Level")

	flags.BoolVar(&conf.LogGraphite, "log-graphite", true, "Log Graphite")
	flags.IntVar(&conf.LogGraphiteLevel, "log-level-graphite", 2, "Log Graphite Level")

	// SST
	flags.IntVar(&conf.SSTSendBuffer, "sst-send-buffer", 16384, "SST send buffer size")
	flags.BoolVar(&conf.LogSST, "log-sst", true, "Log open and close SST transfert")
	flags.IntVar(&conf.LogSSTLevel, "log-level-sst", 1, "Log SST Level")

	// Backup Stream
	flags.BoolVar(&conf.LogBackupStream, "log-backup-stream", true, "To log backup stream process")
	flags.IntVar(&conf.LogBackupStreamLevel, "log-level-backup-stream", 4, "Log Backup Stream Level")

	// Log orchestrator
	flags.BoolVar(&conf.LogOrchestrator, "log-orchestrator", true, "To log orchestrator process")
	flags.IntVar(&conf.LogOrchestratorLevel, "log-level-orchestrator", 2, "Log orchestrator Level")

	// Log topology
	flags.BoolVar(&conf.LogTopology, "log-topology", true, "To log topology process")
	flags.IntVar(&conf.LogTopologyLevel, "log-level-topology", 2, "Log topology Level")

	// Log DB Jobs
	flags.BoolVar(&conf.LogTask, "log-task", true, "To log DB job process")
	flags.IntVar(&conf.LogTaskLevel, "log-level-task", 3, "Log Task Level")

	flags.IntVar(&conf.LogLevelDatabaseOptimize, "log-level-database-optimize", 4, "Log Level for optimizer")

	// Log external script
	flags.BoolVar(&conf.LogExternalScript, "log-external-script", true, "To log external scripts output")
	flags.IntVar(&conf.LogExternalScriptLevel, "log-level-external-script", 3, "Log external scripts Level")

	flags.IntVar(&conf.LogResticLevel, "log-level-restic", 3, "Log Level for restic")
	flags.IntVar(&conf.LogMailerLevel, "log-level-mailer", 3, "Log Level for mailer")

	// Fetchers
	flags.IntVar(&conf.LogLevelDatabaseErrors, "log-level-database-errors", 1, "Log Level for fetcher error log")
	flags.IntVar(&conf.LogLevelDatabaseSqlErrors, "log-level-database-sql-errors", 1, "Log Level for fetcher error log")
	flags.IntVar(&conf.LogLevelDatabaseSlowquery, "log-level-database-slowquery", 2, "Log Level for fetcher slow query log")
	flags.IntVar(&conf.LogLevelDatabaseAudit, "log-level-database-audit", 3, "Log Level for fetcher audit log")
	flags.BoolVar(&conf.LogPlugin, "log-plugin", false, "Enable generic log-tailer plugin checks (errorlog, sqlerrorlog, slowlog 24h windows)")
	flags.BoolVar(&conf.MonitorBinlogEvents, "monitoring-binlog-events", false, "Enable incremental binlog QUERY event scanning (feeds binlog security plugins: cleartext-password, credit-card-leak)")
	flags.BoolVar(&conf.MonitoringLogAPILogin, "monitoring-log-api-login", true, "Log successful API logins to the global server log and security log")
	flags.StringVar(&conf.MonitoringLogAPILoginSilentUsers, "monitoring-log-api-login-silent-users", "system", "Comma-separated list of usernames excluded from API login logging (default: system, used by dbjobs polling)")
	flags.IntVar(&conf.LogSecurityLength, "log-security-length", DefaultSecurityLogLength, "Number of security log entries (API logins, refusals, lockouts) kept in memory for the Security Logs tab (0 = default)")
	flags.BoolVar(&conf.LogAPIAccess, "log-api-access", true, "Keep the API access log (method, path, status, duration, user, address) in memory for the Access Logs tab")
	flags.IntVar(&conf.LogAPIAccessLength, "log-api-access-length", DefaultAPIAccessLogLength, "Number of API access log entries kept in memory for the Access Logs tab (0 = default)")
	flags.IntVar(&conf.LogPluginLevel, "log-level-plugin", 2, "Log verbosity level for log-tailer plugins (1=error,2=warn,3=info,4=debug)")

	// DB Credentials
	flags.StringVar(&conf.User, "db-servers-credential", "root:mariadb", "Database login, specified in the [user]:[password] format")
	flags.StringVar(&conf.Hosts, "db-servers-hosts", "", "Database hosts list to monitor, IP and port (optional), specified in the host:[port] format and separated by commas")
	flags.StringVar(&conf.HostsAdded, "db-servers-hosts-added", "", "Database servers added through the API or the GUI to a cluster whose db-servers-hosts is set in the system configuration: monitored on top of that list (written by replication-manager)")
	flags.BoolVar(&conf.DBServersTLSUseGeneratedCertificate, "db-servers-tls-use-generated-cert", false, "Use the auto generated certificates to connect to database backend")
	flags.BoolVar(&conf.DBServersTLSCompleteGeneratedCertificate, "db-servers-tls-complete-generated-cert", true, "Complete the cluster's generated TLS set when a file is missing (WARN0318): the missing files only, signed by the cluster's CA, never overwriting one")
	flags.StringVar(&conf.HostsTLSCA, "db-servers-tls-ca-cert", "", "Database TLS authority certificate")
	flags.StringVar(&conf.HostsTlsCliKey, "db-servers-tls-client-key", "", "Database TLS client key")
	flags.StringVar(&conf.HostsTlsCliCert, "db-servers-tls-client-cert", "", "Database TLS client certificate")
	flags.StringVar(&conf.HostsTlsSrvKey, "db-servers-tls-server-key", "", "Database TLS server key to push in config")
	flags.StringVar(&conf.HostsTlsSrvCert, "db-servers-tls-server-cert", "", "Database TLS server certificate to push in config")
	flags.StringVar(&conf.HostsTlsSslMode, "db-servers-tls-ssl-mode", "", "Database TLS ssl mode, PREFERRED|DISABLED|REQUIRED|VERIFY_CA|VERIFY_IDENTITY. Default is empty")
	flags.IntVar(&conf.Timeout, "db-servers-connect-timeout", 5, "Database connection timeout in seconds")
	flags.IntVar(&conf.ExecTimeout, "db-servers-exec-timeout", 10, "Database execution timeout in seconds")
	flags.IntVar(&conf.ReadTimeout, "db-servers-read-timeout", 3600, "Database read timeout in seconds")
	flags.IntVar(&conf.DNSTimeout, "db-servers-dns-timeout", 5, "DNS resolution timeout in seconds when resolving database server hostnames")
	flags.IntVar(&conf.DbServersMonitorExtraPort, "db-servers-monitor-extra-port", 0, "Port of repman's own monitoring connections, MariaDB extra_port; db-servers-hosts keeps the service port for proxies and replication. 0 = the db-servers-hosts port")
	flags.StringVar(&conf.PrefMaster, "db-servers-prefered-master", "", "Database preferred candidate in election,  host:[port] format")
	flags.StringVar(&conf.IgnoreSrv, "db-servers-ignored-hosts", "", "Database list of hosts to ignore in election")
	flags.StringVar(&conf.IgnoreSrvRO, "db-servers-ignored-readonly", "", "Database list of hosts not changing read only status")
	flags.StringVar(&conf.MaintenanceSrv, "db-servers-maintenance-hosts", "", "Database list of hosts in maintenance mode, excluded from proxy routing and failover election, restored on restart/reload")
	flags.StringVar(&conf.BackupServers, "db-servers-backup-hosts", "", "Database list of hosts to backup when set can backup a slave")
	flags.StringVar(&conf.DbServersChangeStateScript, "db-servers-state-change-script", "", "Database state change script")
	flags.StringVar(&conf.DbServersBindAddress, "db-servers-bind-address", "", "Database bind address to use for jobs like SST, backup")

	flags.Int64Var(&conf.SwitchWaitKill, "switchover-wait-kill", 5000, "Switchover wait this many milliseconds before killing threads on demoted master")
	flags.IntVar(&conf.SwitchWaitWrite, "switchover-wait-write-query", 10, "Switchover is canceled if a write query is running for this time")
	flags.Int64Var(&conf.SwitchWaitTrx, "switchover-wait-trx", 10, "Switchover is cancel after this timeout in second if can't aquire FTWRL")
	flags.BoolVar(&conf.SwitchSync, "switchover-at-sync", false, "Switchover Only  when state semisync is sync for last status")
	flags.BoolVar(&conf.SwitchGtidCheck, "switchover-at-equal-gtid", false, "Switchover only when slaves are fully in sync")
	flags.BoolVar(&conf.SwitchSlaveWaitCatch, "switchover-slave-wait-catch", true, "Switchover wait for slave to catch with replication, not needed in GTID mode but enable to detect possible issues like witing on old master")
	flags.BoolVar(&conf.SwitchLockUserOnFreeze, "switchover-lock-user-on-freeze", false, "Switchover lock all non replication-manager users on freeze")
	//	flags.BoolVar(&conf.SwitchRedirectOnFreeze, "switchover-redirect-on-freeze", false, "Switchover redirect traffic to dummy")

	flags.BoolVar(&conf.SwitchDecreaseMaxConn, "switchover-decrease-max-conn", true, "Switchover decrease max connection on old master")
	flags.BoolVar(&conf.SwitchoverCopyOldLeaderGtid, "switchover-copy-old-leader-gtid", false, "Switchover copy old leader GTID")
	flags.Int64Var(&conf.SwitchDecreaseMaxConnValue, "switchover-decrease-max-conn-value", 10, "Switchover decrease max connection to this value different according to flavor")
	flags.IntVar(&conf.SwitchSlaveWaitRouteChange, "switchover-wait-route-change", 2, "Switchover wait for external proxy monitoring to discover new topology")
	flags.BoolVar(&conf.SwitchLowerRelease, "switchover-lower-release", false, "Allow switchover to lower release")

	flags.StringVar(&conf.MasterConn, "replication-source-name", "", "Replication channel name to use for multisource")
	flags.StringVar(&conf.ReplicationMultisourceHeadClusters, "replication-multisource-head-clusters", "", "Multi source link to parent cluster, autodiscoverd but can be materialized for bootstraping replication")
	flags.StringVar(&conf.HostsDelayed, "replication-delayed-hosts", "", "Database hosts list that need delayed replication separated by commas")
	flags.IntVar(&conf.HostsDelayedTime, "replication-delayed-time", 3600, "Delayed replication time")
	flags.IntVar(&conf.MasterConnectRetry, "replication-master-connect-retry", 10, "Replication is define using this connection retry timeout")
	flags.IntVar(&conf.MasterRetryCount, "replication-master-retry-count", 100000, "Number of retry to connect to master before failing. Default 100000 by MariaDB 10.6 standard")
	flags.StringVar(&conf.RplUser, "replication-credential", "root:mariadb", "Replication user in the [user]:[password] format")
	flags.BoolVar(&conf.ReplicationSSL, "replication-use-ssl", false, "Replication use SSL encryption to replicate from master")
	flags.StringVar(&conf.ReplicationSSLCa, "replication-ssl-ca", "", "With replication-use-ssl, the CA file on the database hosts that signed the primaries' certificates (MASTER_SSL_CA). Named only when the primary runs a configured certificate; empty: the CA shipped with the ssl tag on provisioned databases, else the replica's ssl_ca when it is the primary's too")
	flags.BoolVar(&conf.ActivePassive, "replication-active-passive", false, "Active Passive topology")
	flags.BoolVar(&conf.MultiMaster, "replication-multi-master", false, "Multi-master topology")
	flags.BoolVar(&conf.MultiMasterConcurrentWrite, "replication-multi-master-concurrent-write", false, "Enable concurrent write on multi-master topology")
	flags.BoolVar(&conf.MultiMasterGrouprep, "replication-multi-master-grouprep", false, "Enable mysql group replication multi-master")
	flags.IntVar(&conf.MultiMasterGrouprepPort, "replication-multi-master-grouprep-port", 33061, "Group replication network port")
	flags.BoolVar(&conf.MultiMasterWsrep, "replication-multi-master-wsrep", false, "Enable Galera wsrep multi-master")
	flags.StringVar(&conf.MultiMasterWsrepSSTMethod, "replication-multi-master-wsrep-sst-method", "mariabackup", "mariabackup|xtrabackup-v2|rsync|mysqldump")
	flags.IntVar(&conf.MultiMasterWsrepPort, "replication-multi-master-wsrep-port", 4567, "wsrep network port")
	flags.StringVar(&conf.TopologyTarget, "topology-target", "master-slave", "Target topology for current cluster. Default 'master-slave'")
	flags.BoolVar(&conf.DynamicTopology, "replication-dynamic-topology", true, "Auto discover topology when changed") //Set to true to keep same behavior
	flags.BoolVar(&conf.MultiMasterRing, "replication-multi-master-ring", false, "Multi-master ring topology")
	flags.BoolVar(&conf.MultiMasterRingUnsafe, "replication-multi-master-ring-unsafe", true, "Allow multi-master ring topology without log slave updates") //Set to true to keep same behavior
	flags.BoolVar(&conf.MultiTierSlave, "replication-multi-tier-slave", false, "Relay slaves topology")
	flags.BoolVar(&conf.MasterSlavePgStream, "replication-master-slave-pg-stream", false, "Postgres streaming replication")
	flags.BoolVar(&conf.MasterSlavePgLogical, "replication-master-slave-pg-logical", false, "Postgres logical replication")
	flags.BoolVar(&conf.PgLogicalDDLReplication, "replication-pg-logical-ddl", true, "Deprecated: the setting replication-plugin-capture-ddl of the plugin repl-postgresql-postgresql-native replaces it (Settings, High Availability, Replication Plugins), and wins when set; still read when that setting is not set. PostgreSQL logical replication: replicate DDL through an event trigger that logs each statement in a published table, applied by the subscribers (PostgreSQL does not replicate DDL)")
	flags.BoolVar(&conf.ReplicationNoRelay, "replication-master-slave-never-relay", true, "Do not allow relay server MSS MXS XXM RSM")
	flags.StringVar(&conf.ReplicationErrorScript, "replication-error-script", "", "Replication error script")
	flags.StringVar(&conf.ReplicationRestartOnSQLErrorMatch, "replication-restart-on-sqlerror-match", "", "Auto restart replication on SQL Error regexep")

	flags.BoolVar(&conf.TopologyStaging, "topology-staging", false, "Use topology staging")
	flags.StringVar(&conf.TopologyStagingRefreshScript, "topology-staging-refresh-script", "", "Topology staging refresh script path. Empty will use copy of embedded template in working directory")
	flags.StringVar(&conf.TopologyStagingPostDetachScript, "topology-staging-post-detach-script", "", "Topology staging post detach script path. Empty will not execute anything")
	flags.StringVar(&conf.ReplicationPluginDestination, "replication-plugin-destination", "", "Analytic child: the destination plugin (repl-mariadb-duckdb-cdc, or its short name duckdb; the binary repl-<source>-<target>-cdc, or replplugin-<name>) that makes and feeds the copies of replication-plugin-tables at the seed from the parent; empty: none")
	flags.StringVar(&conf.ReplicationPluginTables, "replication-plugin-tables", "", "Analytic child: the tables the destination plugin copies, comma separated schema.table or schema.* (empty: none)")
	flags.StringVar(&conf.ReplicationPluginSource, "replication-plugin-source", "master", "ColumnStore or analytic child: the parent server whose binlog the replication plugin reads, master (followed after a failover) or host:port of a dedicated replica")
	flags.IntVar(&conf.ReplicationPluginCheckpointInterval, "replication-plugin-checkpoint-interval", 10, "ColumnStore or analytic child: seconds of binlog per checkpoint of the replication plugin")
	flags.IntVar(&conf.ReplicationPluginStallTimeout, "replication-plugin-stall-timeout", 600, "CDC feed: seconds of a window after which a feed that has work (an init, checkpoints waiting) and applied and read nothing, or whose backlog would take more than 6 windows at its pace, opens WARN0372 naming its indexes and pace; 0 never")
	flags.IntVar(&conf.ReplicationPluginSubscriberTimeout, "replication-plugin-subscriber-timeout", 300, "S3 publish: seconds without news from a reader of the stream (its subscriber object's last-seen time) before its external replica is SlaveErr; 0 never")
	flags.Float64Var(&conf.ReplicationPluginRestoreBatchGB, "replication-plugin-restore-batch-gb", 1, "Analytic child: the size of one part of an index's init, a build or a reload, in GB (its rows' encoded bytes, whatever their width; spooled to disk, never held in memory; 0.01 to 4); a seed's restore checkpoint takes it up to 256 MB")
	flags.IntVar(&conf.ReplicationPluginSortKeyMemoryMB, "replication-plugin-sort-key-memory-mb", 256, "Analytic child: the memory, in MB, the sort of one version part by its index's sort-key may take in the plugin (32 bytes a row: 256 MB holds about 8M rows); a part with more rows is sorted in runs of what it holds, each sorted alone, and WARN0385 says so. 0: 256")
	flags.IntVar(&conf.ReplicationPluginInitWriterMemoryMB, "replication-plugin-init-writer-memory-mb", 0, "Analytic child: the memory, in MB, an index init's writers may take on the target at once: the plugin runs at most this over the engine's per-writer cost writers (a MyRocks load session 160 MB in one transaction, 64 MB committing every replication-plugin-rocksdb-commit-rows rows), never more than replication-plugin-threads. 0: an eighth of prov-db-memory")
	flags.IntVar(&conf.ReplicationPluginRocksdbCommitRows, "replication-plugin-rocksdb-commit-rows", 1000, "Analytic child: a version's init part loaded into a MyRocks table commits every this many rows (rocksdb_commit_in_the_middle and rocksdb_bulk_load_size on the load's session only, given back after; never the live stream, never another engine): small commits group, one writer costs less memory. 0: one transaction per part")
	flags.IntVar(&conf.ReplicationPluginMaxPendingMB, "replication-plugin-max-pending-mb", 0, "Analytic child: the most compressed checkpoints, in MB, a CDC plugin's publisher holds in its local queue before its reader applies them; past it the publisher waits (the index status says so). 0: max(1024, replication-plugin-threads x 512), room for two load windows of one gigabyte parts")
	flags.Float64Var(&conf.ReplicationPluginSpoolMaxGB, "replication-plugin-spool-max-gb", 64, "Analytic child: the most a build's spool may hold on disk, in GB, while an init read by one source session (no BACKUP privilege, or one thread) streams its one SELECT ahead of the uploads; past it, or under 10% free on its filesystem, the build fails with the reason. 0 reads that source by ranges, pausing between them")
	flags.IntVar(&conf.ReplicationPluginPackThreads, "replication-plugin-pack-threads", 0, "Analytic child: the partitions of a new version packed (packed Aria) or published (S3) at once at its init-end, each written by one session into an Aria table of its own (0: replication-plugin-threads; 0 to 64)")
	flags.IntVar(&conf.ReplicationPluginRebuildThreads, "replication-plugin-rebuild-threads", 1, "Analytic child: the partitions a destination rebuilds at once (the S3 archive), independent of replication-plugin-threads (1 to 64; MariaDB 12.3's S3 engine is safe with 1)")
	flags.IntVar(&conf.ReplicationPluginDdlTimeout, "replication-plugin-ddl-timeout", 0, "CDC: seconds one long statement on the target may run, a pack or convert ALTER, a partition's rebuild, a load table's rebuild (0: each statement's default, 30 min a rebuild, 10 min a load table's preparation)")
	flags.BoolVar(&conf.ReplicationPluginManticorePerPartition, "replication-plugin-manticore-per-partition", true, "CDC Manticore index with a partitioning: one real-time table per partition under a distributed table of the index's name that the queries read (off: one real-time table); applied at the index's next init or reload")
	flags.IntVar(&conf.ReplicationPluginManticoreRtMemLimit, "replication-plugin-manticore-rt-mem-limit", 0, "CDC Manticore index: each real-time table's rt_mem_limit in MB (0: a quarter of the app's memory over its partitions, one table 1/32 of it, 128 to 2048); applied at the index's next init or reload")
	flags.IntVar(&conf.ReplicationPluginSwitchTimeout, "replication-plugin-switch-timeout", 0, "CDC: seconds a version's switch (its RENAME or EXCHANGE, waiting for the readers' metadata locks) may wait on the target (0: 600)")
	flags.IntVar(&conf.ReplicationPluginThreadsMax, "replication-plugin-threads-max", 0, "CDC: the most micro checkpoints in flight a reader's self-tuning reaches (from replication-plugin-threads, raised while the applied rows/s rise; its publisher cuts no more ahead), and the most checkpoint uploads its publisher runs at once (raised while the uploaded bytes/s rise; 1: one at a time); 0: 4 x replication-plugin-threads")
	flags.BoolVar(&conf.ReplicationPluginReloadShadow, "replication-plugin-reload-shadow", true, "Analytic child: every build of an index (its first, a reload, a reseed) loads a new version (<table>_<uuid>, a table per partition exchanged into it) while the live version keeps serving, then switches it in by one RENAME TABLE; false empties the live table and loads it in place")
	flags.BoolVar(&conf.ReplicationPluginLoadPkOrder, "replication-plugin-load-pk-order", true, "Analytic child: each partition's load table of a version has one writer at a time (the load's parallelism is the partitions'), so its rows land on contiguous pages and a cold scan reads them with InnoDB's read-ahead; false loads a large part's rows of one partition in slices at once, which interleaves their pages")
	flags.BoolVar(&conf.ReplicationPluginInitLanes, "replication-plugin-init-lanes", true, "Analytic child: an init read by several source sessions reads lanes of its driving key at once (one per destination partition when it partitions by that key's leading column, else equal spans), each in key order: its parts hold several partitions and the build writes them at once; false reads the whole key in order, the parts of one partition after the other")
	flags.BoolVar(&conf.ReplicationPluginLoadPkRebuild, "replication-plugin-load-pk-rebuild", false, "Analytic child: each InnoDB load table of a version is also rebuilt in primary-key order before it joins the version (ALTER TABLE ... FORCE, replication-plugin-threads at once): a second write of the whole version, off by default")
	flags.BoolVar(&conf.ReplicationPluginIndexPkOnly, "replication-plugin-index-pk-only", true, "Denormalized CDC index: its target table gets its primary key only, the rows a change of a joined table reaches resolved on the source through the leading table (needs an index of the source on its foreign key columns, else refused for that index with the reason in its status); off, one lookup key per joined source table, as before. A table keeps its keys until its next reload")
	flags.BoolVar(&conf.ReplicationPluginColumnstoreVersions, "replication-plugin-columnstore-versions", true, "Analytic child: a ColumnStore index builds its reloads as versions (a new table beside the live one, switched in by one RENAME TABLE, the live table serving until then); off, it empties the live table and builds in place")
	flags.BoolVar(&conf.ReplicationPluginColumnstoreCpimport, "replication-plugin-columnstore-cpimport", false, "Analytic child: a ColumnStore index's version is loaded by cpimport on the database node (the jobs task cpimport, its rows streamed by the plugin over TCP: about 10 times LOAD DATA's speed), LOAD DATA when the node's preflight fails (/dev/shm, the ColumnStore ports, cpimport); needs scheduler-jobs-mode api")
	flags.StringVar(&conf.ReplicationPluginS3Compression, "replication-plugin-s3-compression", "zlib", "Analytic child: the COMPRESSION_ALGORITHM of every table the CDC moves to the S3 engine (zlib, or none)")
	flags.IntVar(&conf.ReplicationPluginThreads, "replication-plugin-threads", 2, "Analytic child: the workers that load an index's init, one partition each at a time (1 to 64)")
	flags.IntVar(&conf.ReplicationPluginMergeInterval, "replication-plugin-merge-interval", 0, "ColumnStore or analytic child: seconds between two merges of the InnoDB staging into the destination; 0 applies each checkpoint to the destination, except an index on a column store (ColumnStore, DuckDB, S3), which then merges every 60 s")
	flags.IntVar(&conf.ReplicationPluginMergeIntervalMax, "replication-plugin-merge-interval-max", 3600, "Analytic child: the longest merge period, in seconds, of an index that merges its staging (a column store): the period self-tunes to twice the average merge duration when that is longer than its merge interval, up to this (at most 86400); 0 gives 3600; equal to the merge interval turns the self-tuning off")
	flags.BoolVar(&conf.ReplicationPluginFeedEnabled, "replication-plugin-feed-enabled", true, "CDC feed: the feed runs (its start and stop, from the GUI or the replication interface); off keeps its position and what it created on the source")
	flags.StringVar(&conf.ReplicationPluginFeedSourceCluster, "replication-plugin-feed-source-cluster", "", "CDC feed into this cluster: the source cluster of another engine (PostgreSQL) whose changes the feed carries; empty: no feed")
	flags.StringVar(&conf.ReplicationPluginFeedSchemaMap, "replication-plugin-feed-schema-map", "", "S3 CDC feed: the source schemas written into other databases of this cluster, source:destination comma separated (replication_manager_schema:tpcc); a change takes effect on a stream reset (the rows already applied stay where they are)")
	flags.StringVar(&conf.ReplicationPluginFeedDatabase, "replication-plugin-feed-database", "", "CDC feed: the database of the source the feed reads (PostgreSQL streams one database)")
	flags.StringVar(&conf.ReplicationPluginFeedTables, "replication-plugin-feed-tables", "", "CDC feed: the source tables carried, comma separated schema.table or schema.*")
	flags.BoolVar(&conf.ReplicationPluginFeedCreateSourceObjects, "replication-plugin-feed-create-source-objects", false, "CDC feed: allow the feed to create its publication and replication slot on the source (a change of the source database: off by default)")
	flags.IntVar(&conf.ReplicationPluginFeedRetainedMax, "replication-plugin-feed-retained-max", 10240, "CDC feed: MB of WAL the feed's replication slot may keep on the source; above, the feed drops its own slot, stops, and needs a new initial load")
	flags.BoolVar(&conf.ReplicationPluginPublishEnabled, "replication-plugin-publish-enabled", false, "S3 CDC stream, source side: publish the tables of replication-plugin-publish-tables into the bucket")
	flags.StringVar(&conf.ReplicationPluginPublishTables, "replication-plugin-publish-tables", "", "S3 CDC stream, source side: the tables published, comma separated schema.table or schema.* (table mode, init by select on a consistent snapshot)")
	flags.StringVar(&conf.ReplicationPluginPublishS3Provider, "replication-plugin-publish-s3-provider", "", "S3 CDC stream, source side: the S3 provider of the cluster the stream goes to; empty: no stream (the off switch)")
	flags.StringVar(&conf.ReplicationPluginPublishS3Bucket, "replication-plugin-publish-s3-bucket", "", "S3 CDC stream, source side: the bucket; empty: the provider's own bucket. The stream's path in it is publishers/<plugin>/<instance uri>/<cluster>, under the Cloud18 account's folder with the Cloud18 SSO")
	flags.StringVar(&conf.ReplicationPluginPublishCloud18User, "replication-plugin-publish-cloud18-user", "", "S3 CDC stream, source side, Cloud18 SSO provider: the Cloud18 account the stream runs as, recorded when a Cloud18 user starts it (its folder in the bucket); cleared to change it")
	flags.StringVar(&conf.ReplicationPluginPublishCloud18Password, "replication-plugin-publish-cloud18-password", "", "S3 CDC stream, source side, Cloud18 SSO provider: the password of replication-plugin-publish-cloud18-user when it is not the account this replication-manager is registered with (encrypted in the credential store)")
	flags.StringVar(&conf.ReplicationPluginPublishStartedBy, "replication-plugin-publish-started-by", "", "S3 CDC stream, source side, Cloud18 SSO provider: who started the link, recorded with the account it runs as (an instance admin starts it as the registered account); cleared with it")
	flags.StringVar(&conf.ReplicationPluginS3FilesS3Provider, "replication-plugin-s3files-s3-provider", "", "Parquet-files CDC destination (target-engine s3files, enterprise, preview): the S3 provider of the cluster its indexes write into (a provider with its own keys); empty: no s3files index runs (the off switch)")
	flags.StringVar(&conf.ReplicationPluginS3FilesBucket, "replication-plugin-s3files-bucket", "", "Parquet-files CDC destination: the bucket, made when missing; empty: the provider's own bucket")
	flags.StringVar(&conf.ReplicationPluginS3FilesPrefix, "replication-plugin-s3files-prefix", "", "Parquet-files CDC destination: the folder of this cluster's indexes in the bucket (<prefix>/<schema>/<table>/); empty: the source cluster's name")
	flags.StringVar(&conf.ReplicationPluginFeedS3Provider, "replication-plugin-feed-s3-provider", "", "S3 CDC stream, destination side: the S3 provider of the cluster the stream is read from; empty: no S3 feed (the off switch)")
	flags.StringVar(&conf.ReplicationPluginFeedS3Bucket, "replication-plugin-feed-s3-bucket", "", "S3 CDC stream, destination side: the bucket; empty: the provider's own bucket")
	flags.StringVar(&conf.ReplicationPluginFeedS3SourceUri, "replication-plugin-feed-s3-source-uri", "", "S3 CDC stream, destination side: the URI of the source replication-manager (domain.subdomain.zone), the first part of the stream's path in the bucket")
	flags.StringVar(&conf.ReplicationPluginFeedS3SourceCluster, "replication-plugin-feed-s3-source-cluster", "", "S3 CDC stream, destination side: the source cluster, in the stream's path")
	flags.StringVar(&conf.ReplicationPluginFeedS3Plugin, "replication-plugin-feed-s3-plugin", "repl-mariadb-mariadb-cdc", "S3 CDC stream, destination side: the replication plugin of the stream, in its path and the plugin that applies it")
	flags.StringVar(&conf.ReplicationPluginFeedCloud18User, "replication-plugin-feed-cloud18-user", "", "S3 CDC stream, destination side, Cloud18 SSO provider: the Cloud18 account the feed runs as, recorded when a Cloud18 user starts it (the source's account: the same folder); cleared to change it")
	flags.StringVar(&conf.ReplicationPluginFeedCloud18Password, "replication-plugin-feed-cloud18-password", "", "S3 CDC stream, destination side, Cloud18 SSO provider: the password of replication-plugin-feed-cloud18-user when it is not the account this replication-manager is registered with (encrypted in the credential store)")
	flags.StringVar(&conf.ReplicationPluginFeedStartedBy, "replication-plugin-feed-started-by", "", "S3 CDC stream, destination side, Cloud18 SSO provider: who started the link, recorded with the account it runs as (an instance admin starts it as the registered account); cleared with it")
	flags.StringVar(&conf.StagingProxyHosts, "staging-proxy-hosts", "", "Staging proxy hosts list to monitor separated by commas")
	flags.StringVar(&conf.StagingServerHost, "staging-server-host", "", "Staging database host")

	flags.StringVar(&conf.PreScript, "failover-pre-script", "", "Path of pre-failover script")
	flags.StringVar(&conf.PostScript, "failover-post-script", "", "Path of post-failover script")
	flags.BoolVar(&conf.ReadOnly, "failover-readonly-state", true, "Failover Switchover set slaves as read-only")
	flags.BoolVar(&conf.FailoverSemiSyncState, "failover-semisync-state", false, "Failover Switchover set semisync slave master state")
	flags.BoolVar(&conf.FailoverDivergentData, "failover-divergent-data", true, "Failover Switchover on slave where checksum table resport divergent dataset")
	flags.BoolVar(&conf.SuperReadOnly, "failover-superreadonly-state", false, "Failover Switchover set slaves as super-read-only")
	flags.StringVar(&conf.FailMode, "failover-mode", "manual", "Failover is manual or automatic")
	flags.BoolVar(&conf.FailoverMdevCheck, "failover-mdev-check", false, "Failover is prevented if cluster has MDEV issues")
	flags.StringVar(&conf.FailoverMdevLevel, "failover-mdev-level", "blocker", "Failover is prevented if cluster has MDEV issues with severity level. Bug level will also include higher severity i.e. critical will also have blocker. Valid values are (blocker|critical|major). Default 'blocker'")
	flags.Int64Var(&conf.FailMaxDelay, "failover-max-slave-delay", 30, "Election ignore slave with replication delay over this time in sec")
	flags.BoolVar(&conf.FailRestartUnsafe, "failover-restart-unsafe", false, "Failover when cluster down if a slave is start first ")
	flags.IntVar(&conf.FailLimit, "failover-limit", 5, "Failover is canceld if already failover this number of time (0: unlimited)")
	flags.Int64Var(&conf.FailTime, "failover-time-limit", 0, "Failover is canceled if timer in sec is not passed with previous failover (0: do not wait)")
	flags.BoolVar(&conf.FailSync, "failover-at-sync", false, "Failover only when state semisync is sync for last status")
	flags.BoolVar(&conf.FailEventScheduler, "failover-event-scheduler", false, "Failover event scheduler")
	flags.BoolVar(&conf.FailoverSwitchToPrefered, "failover-switch-to-prefered", false, "Failover always pick most up to date slave following it with switchover to prefered leader")
	flags.BoolVar(&conf.FailEventStatus, "failover-event-status", false, "Failover event status ENABLE OR DISABLE ON SLAVE")
	flags.BoolVar(&conf.CheckFalsePositiveHeartbeat, "failover-falsepositive-heartbeat", true, "Failover checks that slaves do not receive heartbeat")
	flags.IntVar(&conf.CheckFalsePositiveHeartbeatTimeout, "failover-falsepositive-heartbeat-timeout", 3, "Failover checks that slaves do not receive heartbeat detection timeout ")
	flags.BoolVar(&conf.CheckFalsePositiveExternal, "failover-falsepositive-external", false, "Failover checks that http//master:80 does not reponse 200 OK header")
	flags.IntVar(&conf.CheckFalsePositiveExternalPort, "failover-falsepositive-external-port", 80, "Failover checks external port")
	flags.IntVar(&conf.MaxFail, "failover-falsepositive-ping-counter", 5, "Failover after this number of ping failures (interval 1s)")
	flags.IntVar(&conf.FailoverLogFileKeep, "failover-log-file-keep", 5, "Purge log files taken during failover")
	flags.BoolVar(&conf.FailoverCheckDelayStat, "failover-check-delay-stat", false, "Use delay avg statistic for failover decision")
	flags.BoolVar(&conf.DelayStatCapture, "delay-stat-capture", false, "Capture hourly statistic for delay average")
	flags.BoolVar(&conf.PrintDelayStat, "print-delay-stat", false, "Print captured delay statistic")
	flags.BoolVar(&conf.PrintDelayStatHistory, "print-delay-stat-history", false, "Print captured delay statistic history")
	flags.IntVar(&conf.PrintDelayStatInterval, "print-delay-stat-interval", 1, "Interval for printing delay stat (in minutes)")
	flags.IntVar(&conf.DelayStatRotate, "delay-stat-rotate", 72, "Number of hours before rotating the delay stat")

	flags.BoolVar(&conf.Autoseed, "autoseed", false, "Automatic join a standalone node")
	flags.BoolVar(&conf.Autorejoin, "autorejoin", true, "Automatic rejoin a failed master")
	flags.BoolVar(&conf.AutorejoinBackupBinlog, "autorejoin-backup-binlog", true, "backup ahead binlogs events when old master rejoin")
	flags.StringVar(&conf.RejoinScript, "autorejoin-script", "", "Path of failed leader rejoin script")
	flags.BoolVar(&conf.AutorejoinSemisync, "autorejoin-flashback-on-sync", true, "Automatic rejoin failed leader via flashback if semisync SYNC ")
	flags.BoolVar(&conf.AutorejoinNoSemisync, "autorejoin-flashback-on-unsync", false, "Automatic rejoin failed leader flashback if semisync NOT SYNC ")
	flags.BoolVar(&conf.AutorejoinFlashback, "autorejoin-flashback", false, "Automatic rejoin ahead failed leader via binlog flashback")
	flags.BoolVar(&conf.AutorejoinAsyncFlashbackDropBinlog, "autorejoin-async-flashback-drop-binlog", true, "After the flashback of an asynchronous failed leader, drop its binary log (its lost events copied first) and set its gtid_binlog_state to the rejoin position; false keeps it, and with gtid_strict_mode the rejoin position is then refused (error 1947)")
	flags.IntVar(&conf.AutorejoinAsyncFlashbackDropBinlogMaxTransactions, "autorejoin-async-flashback-drop-binlog-max-transactions", 10000, "Most lost transactions the flashback rejoin drops the binary log for; above it the binary log is kept and the rejoin falls back to a reseed (0 = the default, 10000)")
	flags.BoolVar(&conf.AutorejoinZFSFlashback, "autorejoin-zfs-flashback", false, "Automatic rejoin ahead failed leader via previous ZFS snapshot")
	flags.BoolVar(&conf.AutorejoinMysqldump, "autorejoin-mysqldump", false, "Automatic rejoin ahead failed leader via direct current master dump")
	flags.BoolVar(&conf.AutorejoinPhysicalBackup, "autorejoin-physical-backup", false, "Automatic rejoin ahead failed leader via reseed previous phyiscal backup")
	flags.BoolVar(&conf.AutorejoinLogicalBackup, "autorejoin-logical-backup", false, "Automatic rejoin ahead failed leader via reseed previous logical backup")
	flags.StringVar(&conf.AutorejoinBackupSelectorLogical, "autorejoin-backup-selector-logical", "", "JSON RestoreSelector choosing WHICH logical backup an automatic rejoin restores from (empty = newest, any origin/repo/location). Build and validate it with a manual rejoin, then set it here to promote that choice to automatic.")
	flags.StringVar(&conf.AutorejoinBackupSelectorPhysical, "autorejoin-backup-selector-physical", "", "JSON RestoreSelector choosing WHICH physical backup an automatic rejoin restores from (empty = newest, any origin/repo/location). Build and validate it with a manual rejoin, then set it here to promote that choice to automatic.")
	flags.BoolVar(&conf.AutorejoinSlavePositionalHeartbeat, "autorejoin-slave-positional-heartbeat", false, "Automatic rejoin extra slaves via pseudo gtid heartbeat for positional replication")
	flags.BoolVar(&conf.AutorejoinForceRestore, "autorejoin-force-restore", false, "Automatic rejoin ahead force full new leader backup restore")

	flags.StringVar(&conf.AlertScript, "alert-script", "", "Path for alerting script server status change")
	flags.StringVar(&conf.SlackURL, "alert-slack-url", "", "Slack webhook URL to alert")
	flags.StringVar(&conf.AlertWebhookAllowedNetworks, "alert-webhook-allowed-networks", "", "Networks (CIDR or address, comma-separated) the alert webhooks (Slack, Mattermost) may reach even when private or internal; link-local and cloud metadata addresses stay refused. Private networks are allowed by default on-premise and refused on a Cloud18 instance")
	flags.StringVar(&conf.SlackChannel, "alert-slack-channel", "#support", "Slack channel to alert")
	flags.StringVar(&conf.SlackUser, "alert-slack-user", "", "Slack user for alert")

	flags.StringVar(&conf.PushoverAppToken, "alert-pushover-app-token", "", "Pushover App Token for alerts")
	flags.StringVar(&conf.PushoverUserToken, "alert-pushover-user-token", "", "Pushover User Token for alerts")

	flags.StringVar(&conf.ProvOpensvcP12Secret, "opensvc-p12-secret", "", "OpenSVC Secret")

	flags.StringVar(&conf.TeamsUrl, "alert-teams-url", "", "Teams url channel for alerts")
	flags.StringVar(&conf.TeamsProxyUrl, "alert-teams-proxy-url", "", "Proxy url for Teams Webhook")
	flags.StringVar(&conf.TeamsAlertState, "alert-teams-state", "", "State Code for Teams Alert : ERR|WARN|INFO")

	flags.IntVar(&conf.AlertQueueLimit, "alert-queue-limit", 1000, "Max alerts waiting to be sent, per alert channel. When a channel does not keep up (down, slow), the oldest waiting alert is dropped and counted (WARN0360). <= 0 falls back to this default, never unbounded")
	flags.IntVar(&conf.AlertSendTimeout, "alert-send-timeout", 10, "Timeout in seconds of one alert send to Teams or Pushover")
	flags.IntVar(&conf.AlertScriptTimeout, "alert-script-timeout", 300, "Timeout in seconds of one run of alert-script, killed after it")
	flags.BoolVar(&conf.AlertAlertmanager, "alert-alertmanager", false, "Send the alerts of monitoring-alert-trigger to Prometheus Alertmanager")
	flags.StringVar(&conf.AlertAlertmanagerURL, "alert-alertmanager-url", "", "Prometheus Alertmanager URLs, comma separated (http://am1:9093,http://am2:9093): every peer gets the alerts")
	flags.StringVar(&conf.AlertAlertmanagerUser, "alert-alertmanager-user", "", "Prometheus Alertmanager basic auth user")
	flags.StringVar(&conf.AlertAlertmanagerPassword, "alert-alertmanager-password", "", "Prometheus Alertmanager basic auth password (a secret: encrypted in the config, never logged)")
	flags.StringVar(&conf.AlertAlertmanagerBearerToken, "alert-alertmanager-bearer-token", "", "Prometheus Alertmanager bearer token, wins over basic auth (a secret: encrypted in the config, never logged)")
	flags.BoolVar(&conf.AlertAlertmanagerTLSSkipVerify, "alert-alertmanager-tls-skip-verify", false, "Do not verify the TLS certificate of Prometheus Alertmanager")
	flags.IntVar(&conf.AlertAlertmanagerTimeout, "alert-alertmanager-timeout", 10, "Timeout in seconds of one post to Prometheus Alertmanager")
	flags.IntVar(&conf.AlertAlertmanagerResendInterval, "alert-alertmanager-resend-interval", 60, "Interval in seconds at which the firing alerts are posted again to Prometheus Alertmanager, shorter than its resolve_timeout (default 5m)")
	flags.BoolVar(&conf.AlertTelegram, "alert-telegram", false, "Send the alerts of monitoring-alert-trigger and the server state changes to Telegram")
	flags.StringVar(&conf.AlertTelegramBotToken, "alert-telegram-bot-token", "", "Telegram bot token (a secret: encrypted in the config, never logged)")
	flags.StringVar(&conf.AlertTelegramChatID, "alert-telegram-chat-id", "", "Telegram chat ids, comma separated (a user or group id, -100... for a channel, or @channelname)")
	flags.StringVar(&conf.AlertTelegramParseMode, "alert-telegram-parse-mode", "", "Telegram message format: empty for plain text, or MarkdownV2")
	flags.StringVar(&conf.AlertTelegramAPIURL, "alert-telegram-api-url", "https://api.telegram.org", "Telegram Bot API base URL")
	flags.IntVar(&conf.AlertTelegramTimeout, "alert-telegram-timeout", 10, "Timeout in seconds of one Telegram send")

	conf.CheckType = "tcp"
	flags.BoolVar(&conf.CheckReplFilter, "check-replication-filters", true, "Check that possible master have equal replication filters")
	flags.BoolVar(&conf.CheckBinFilter, "check-binlog-filters", true, "Check that possible master have equal binlog filters")
	flags.BoolVar(&conf.CheckGrants, "check-grants", true, "Check that possible master have equal grants")
	flags.BoolVar(&conf.RplChecks, "check-replication-state", true, "Check replication status when electing master server")
	flags.BoolVar(&conf.RplCheckErrantTrx, "check-replication-errant-trx", true, "Check replication have no errant transaction in MySQL GTID")
	flags.IntVar(&conf.CheckBinServerId, "check-binlog-server-id", 10000, "Server ID for checking binlogs timestamps")

	flags.StringVar(&conf.APIPort, "api-port", "10005", "Rest API listen port")
	flags.StringVar(&conf.APIUsers, "api-credentials", "admin:repman", "Rest API user list user:password,..")
	flags.StringVar(&conf.APIUsersExternal, "api-credentials-external", "", "Rest API user list user:password,.. as dba:repman,foo:bar")
	flags.StringVar(&conf.APIUsersACLAllow, "api-credentials-acl-allow", "admin:cluster db proxy prov global grant show sale extrole terminal app token alert,dba:cluster proxy db token-create,foo:", "User acl allow")
	flags.StringVar(&conf.APIUsersACLAllowExternal, "api-credentials-acl-allow-external", "", "User dynamic acl allow")
	flags.StringVar(&conf.APIUsersACLDiscard, "api-credentials-acl-discard", "", "User acl discard")
	flags.StringVar(&conf.APIUsersACLDiscardExternal, "api-credentials-acl-discard-external", "", "User dynamic acl discard")
	flags.StringVar(&conf.APIBind, "api-bind", "0.0.0.0", "Rest API bind ip")
	flags.BoolVar(&conf.APIHttpsBind, "api-https-bind", false, "Bind API call to https Web UI will error with http")
	flags.BoolVar(&conf.APISecureConfig, "api-credentials-secure-config", true, "Need JWT token to download config tar.gz")
	flags.BoolVar(&conf.APIAutologin, "api-autologin", false, "Enable unauthenticated auto-login token endpoint (trusted networks only)")
	flags.StringVar(&conf.APIAutologinUser, "api-autologin-user", "admin", "Username to generate a token for when api-autologin is enabled")
	flags.StringVar(&conf.APIDashboardUser, "api-dashboard-user", "", "Read-only user for the /dashboard public endpoint (empty = disabled)")
	flags.StringVar(&conf.APITrustedNetworks, "api-trusted-networks", "127.0.0.1/32,::1/128", "Comma-separated CIDRs whose direct callers (TCP peer, never a forwarded header) may use the credential-less endpoints api-autologin and api-dashboard-user; never list a gateway or proxy that relays the public")
	flags.StringVar(&conf.APIPublicURL, "api-public-url", "https://127.0.0.1:10005", "Public address of monitoring API Used for cloud18 OAuth callback")
	flags.StringVar(&conf.OAuthProvider, "api-oauth-provider-url", "https://gitlab.signal18.io", "API OAuth Provider URL")
	flags.StringVar(&conf.OAuthClientID, "api-oauth-client-id", "", "API OAuth Client ID")
	flags.StringVar(&conf.OAuthClientSecret, "api-oauth-client-secret", "", "API OAuth Client Secret")

	// To prevent flooding of same error message in stderr
	flags.BoolVar(&conf.APIErrorSuppress, "api-error-suppress", false, "Suppress same error message in API response beyond limit")
	flags.IntVar(&conf.APIErrorLimit, "api-error-limit", 5, "Limit of same error message in API response")
	flags.IntVar(&conf.APIErrorLimitDuration, "api-error-limit-duration", 1, "Time in minutes before reseting error limit")
	flags.BoolVar(&conf.APIErrorDisregardPort, "api-error-disregard-port", true, "Use same hash for error message with or without port")

	//vault
	flags.StringVar(&conf.VaultServerAddr, "vault-server-addr", "", "Vault server address")
	flags.StringVar(&conf.VaultRoleId, "vault-role-id", "", "Vault role id")
	flags.StringVar(&conf.VaultSecretId, "vault-secret-id", "", "Vault secret id")
	flags.StringVar(&conf.VaultMode, "vault-mode", cluster.VaultConfigStoreV2, "Vault mode : config_store_v2|database_engine")
	flags.StringVar(&conf.VaultMount, "vault-mount", "kv", "Vault mount for the secret")
	flags.StringVar(&conf.VaultAuth, "vault-auth", "approle", "Vault auth method : approle|jwt|userpass|ldap|token|github|alicloud|aws|azure|gcp|kerberos|kubernetes|radius (jwt: the Cloud18 identity token, role vault-role-id, else replication-manager)")
	flags.StringVar(&conf.VaultToken, "vault-token", "", "Vault Token")
	flags.IntVar(&conf.SecretKvQueueLimit, "secret-kv-queue-limit", 1000, "Max secret versions waiting to be written to the credential store entries (secret-kv); the oldest are dropped once exceeded, and a full pass writes every secret again once the queue drains. <= 0 falls back to this default, never unbounded")
	flags.IntVar(&conf.SecretKvWriteTimeout, "secret-kv-write-timeout", 10, "Timeout in seconds of each write (and of the login) to a credential store entry")
	flags.IntVar(&conf.SecretKvStartTimeout, "secret-kv-start-timeout", 3, "Timeout in seconds of the read of the vault entries at a cluster's start, for the secrets the local versioned file does not hold (versioning off, or no version yet); past it the cluster starts on what it has and the entry is behind (WARN0269)")
	flags.IntVar(&conf.SecretKvRetryInterval, "secret-kv-retry-interval", 60, "Seconds between two tries of the writes to a credential store entry that failed")
	flags.BoolVar(&conf.LogVault, "log-vault", true, "Log vault debug")
	flags.IntVar(&conf.LogVaultLevel, "log-level-vault", 1, "Log level for vault")

	flags.StringVar(&conf.GitUrl, "git-url", "", "GitHub URL repository to store config file")
	flags.StringVar(&conf.GitUsername, "git-username", "", "GitHub username")
	flags.StringVar(&conf.GitAccesToken, "git-acces-token", "", "GitHub personnal acces token")
	flags.StringVar(&conf.GitPullAccesToken, "git-pull-access-token", "", "Access token of git-url-pull when it differs from git-acces-token (a Cloud18 registration keeps one project token per repository)")
	flags.IntVar(&conf.Cloud18GitProjectID, "cloud18-git-project-id", 0, "GitLab project id of the instance's Cloud18 config repository, set by a registration through Cloud18 (its project token renews itself)")
	flags.IntVar(&conf.Cloud18GitPullProjectID, "cloud18-git-pull-project-id", 0, "GitLab project id of the instance's Cloud18 pull repository, set by a registration through Cloud18")
	flags.StringVar(&conf.Cloud18GitTokenExpires, "cloud18-git-token-expires", "", "End date (YYYY-MM-DD) of the Cloud18 project tokens, renewed before it")
	flags.BoolVar(&conf.Cloud18Unregister, "cloud18-unregister", false, "Request to unregister the instance from Cloud18, pushed to its config repository for the back office (#2159)")
	flags.IntVar(&conf.GitMonitoringTicker, "git-monitoring-ticker", 3600, "Git push periodic interval in seconds. Real config changes push on-change (dirty-gated, ~60s) independent of this timer; this interval is the safety-net full push AND the cadence on which the throttled agents.json runtime feed is staged for the BO. Lower it for fresher agent capacity, not for config latency.")
	flags.BoolVar(&conf.GitConfigSyncStandby, "git-config-sync-standby", true, "Pull config from git when cluster is standby with arbitration")
	// flags.IntVar(&conf.GitMinWorker, "git-min-worker", 1, "Minimum number of worker to add files for git commit")
	// flags.IntVar(&conf.GitMaxWorker, "git-max-worker", 5, "Maximum number of worker to add files for git commit")
	flags.BoolVar(&conf.LogGit, "log-git", true, "To log clone/push/pull from git")
	flags.IntVar(&conf.LogGitLevel, "log-level-git", 2, "Log GIT Level")

	flags.BoolVar(&conf.LogSupport, "log-support", true, "To log errors or warns about cloud18 connect")
	flags.IntVar(&conf.LogSupportLevel, "log-level-support", 2, "Log Support Level")

	flags.IntVar(&conf.LogStatsLevel, "log-level-stats", 1, "Log Stats Level")

	//flags.BoolVar(&conf.Daemon, "daemon", true, "Daemon mode. Do not start the Termbox console")
	conf.Daemon = true
	flags.IntVar(&conf.CacheStaticMaxAge, "cache-static-max-age", 18000, "Cache Max Age Duration for static files")

	flags.BoolVar(&conf.ForceSlaveReadOnly, "force-slave-readonly", true, "Automatically activate read only on slave")
	flags.BoolVar(&conf.ForceSlaveHeartbeat, "force-slave-heartbeat", false, "Automatically activate heartbeat on slave")
	flags.IntVar(&conf.ForceSlaveHeartbeatRetry, "force-slave-heartbeat-retry", 5, "Replication heartbeat retry on slave")
	flags.IntVar(&conf.ForceSlaveHeartbeatTime, "force-slave-heartbeat-time", 3, "Replication heartbeat time")
	flags.BoolVar(&conf.ForceSlaveGtid, "force-slave-gtid-mode", false, "Automatically activate gtid mode on slave")
	flags.BoolVar(&conf.ForceSlaveGtidStrict, "force-slave-gtid-mode-strict", false, "Automatically activate GTID strict mode")
	flags.BoolVar(&conf.ForceSlaveNoGtid, "force-slave-no-gtid-mode", false, "Automatically activate no gtid mode on slave")
	flags.BoolVar(&conf.ForceSlaveSemisync, "force-slave-semisync", false, "Automatically activate semisync on slave")
	flags.BoolVar(&conf.ForceBinlogRow, "force-binlog-row", false, "Automatically activate binlog row format on master")
	flags.BoolVar(&conf.ForceBinlogAnnotate, "force-binlog-annotate", false, "Automatically activate annotate event")
	flags.BoolVar(&conf.ForceBinlogSlowqueries, "force-binlog-slowqueries", false, "Automatically activate long replication statement in slow log")
	flags.BoolVar(&conf.ForceBinlogChecksum, "force-binlog-checksum", false, "Automatically force  binlog checksum")
	flags.BoolVar(&conf.ForceBinlogCompress, "force-binlog-compress", false, "Automatically force binlog compression")
	flags.BoolVar(&conf.ForceBinlogPurge, "force-binlog-purge", false, "Automatically force binlog purge")
	flags.BoolVar(&conf.ForceBinlogPurgeReplicas, "force-binlog-purge-replicas", false, "Automatically force binlog purge replicas based on oldest master binlog when master purged")
	flags.BoolVar(&conf.ForceBinlogPurgeOnRestore, "force-binlog-purge-on-restore", false, "Automatically force binlog purge on restore")
	flags.IntVar(&conf.ForceBinlogPurgeTotalSize, "force-binlog-purge-total-size", 0, "With force-binlog-purge, the binlog budget in GB: the primary's binlogs beyond it are purged (max_binlog_total_size on MariaDB 11.4+); 0 follows the disk: (plan disk - data) / 2 on a provisioned cluster, the binlogs plus half the free space of the measured data disk, else 30; never below two binlog files")
	flags.IntVar(&conf.ForceBinlogPurgeMinReplica, "force-binlog-purge-min-replica", 1, "Minimum of replica(s) needed for purging binary log")
	flags.BoolVar(&conf.ForceDiskRelayLogSizeLimit, "force-disk-relaylog-size-limit", false, "Automatically limit the size of relay log on disk ")
	flags.Uint64Var(&conf.ForceDiskRelayLogSizeLimitSize, "force-disk-relaylog-size-limit-size", 1000000000, "Automatically limit the size of relay log on disk to 1G")
	flags.BoolVar(&conf.ForceInmemoryBinlogCacheSize, "force-inmemory-binlog-cache-size", false, "Automatically adapt binlog cache size based on monitoring")
	flags.BoolVar(&conf.ForceSlaveStrict, "force-slave-strict", false, "Slave mode to error when replica diverge")
	flags.BoolVar(&conf.ForceSlaveIdempotent, "force-slave-idempotent", false, "Slave mode to repair when replica diverge using full master row event")
	flags.StringVar(&conf.ForceSlaveParallelMode, "force-slave-parallel-mode", "", "serialized|minimal|conservative|optimistic|aggressive| empty for no enforcement")
	flags.BoolVar(&conf.ForceSyncBinlog, "force-sync-binlog", false, "Automatically force master crash safe")
	flags.BoolVar(&conf.ForceSyncInnoDB, "force-sync-innodb", false, "Automatically force master innodb crash safe")
	flags.BoolVar(&conf.ForceNoslaveBehind, "force-noslave-behind", false, "Automatically force no slave behing")

	flags.BoolVar(&conf.HttpServ, "http-server", true, "Start the HTTP server")
	flags.BoolVar(&conf.ApiServ, "api-server", true, "Start the API HTTPS server")
	flags.BoolVar(&conf.ApiSwaggerEnabled, "api-swagger-enabled", true, "Start the API with Swagger")
	flags.BoolVar(&conf.MCPServ, "mcp-server", false, "Start MCP server for AI assistant integration")
	flags.BoolVar(&conf.ApiV3Serv, "api-v3-server", false, "Serve the v3 API (gRPC and its JSON gateway under /v3/) on the API port")
	flags.StringVar(&conf.MCPServerAuth, "mcp-server-auth", config.ConstMCPAuthAuto, "Logins the MCP accepts: cloud18 (a Cloud18 login, a realm token or a Sign in with Cloud18 session with its second factor when cloud18-login-acr asks one, or an API token; a local password login refused), any (every login of the API), auto (cloud18 on an instance registered to Cloud18, any otherwise). An unknown value acts as cloud18. Where Sign in with Cloud18 is on (cloud18-sso-login), the same rule sets the login: under cloud18 the login page goes straight to Cloud18, the user and password form only in its admin zone (/login?admin), and /api/login refuses local accounts other than admin accounts and system; elsewhere (on-premise) local accounts stay. API tokens stay valid; recovery: any in config.toml. The stdio transport carries no login: it starts only with mcp-auth-enabled=false")
	flags.StringVar(&conf.MCPTransport, "mcp-transport", "api", "MCP transport: api (mounted on the HTTP and HTTPS API listeners at /api/mcp, default), sse (own listener on mcp-port), stdio, or both (sse + stdio)")
	flags.StringVar(&conf.MCPPort, "mcp-port", "10007", "MCP standalone SSE listen port (transport sse/both only)")
	flags.StringVar(&conf.MCPBindAddr, "mcp-bind-address", "localhost", "MCP server bind address")
	flags.StringVar(&conf.MCPAdvertiseAddr, "mcp-advertise-address", "", "MCP public base URL (e.g. http://repman.example.com:10007); overrides mcp-bind-address for SSE endpoint advertisements (useful behind Docker port mappings or reverse proxies)")
	flags.IntVar(&conf.MCPKeepAliveInterval, "mcp-keep-alive-interval", 10, "Seconds between two pings on an MCP SSE stream, so that a reverse proxy does not close it while a slow tool runs (0 = no ping)")
	flags.BoolVar(&conf.MCPAuthEnabled, "mcp-auth-enabled", true, "Require a bearer on MCP /sse and /message: an interactive login JWT or a user-issued API token (token create); every tool then runs under that user's cluster ACL. false = unrestricted (needed for stdio transport")
	flags.BoolVar(&conf.AssistantEnabled, "assistant-enabled", true, "Vigie, the assistant of the GUI: it answers once its commercial plugin is delivered and verified, the licence of the instance covers it and a variant of its model fits the memory; false: nothing starts and the GUI does not show it")
	flags.StringVar(&conf.AssistantLLMProvider, "assistant-llm-provider", "local", "Who writes Vigie's answers: local (the model delivered with the plugin), anthropic, mistral or openai-compatible (an external provider: the question and the redacted state of the cluster are sent to it; the local model answers when it fails)")
	flags.StringVar(&conf.AssistantLLMEndpoint, "assistant-llm-endpoint", "", "The external provider's endpoint: required for openai-compatible; empty, the provider's public API for anthropic and mistral")
	flags.StringVar(&conf.AssistantLLMModel, "assistant-llm-model", "", "The external provider's model, chosen by the administrator (no default); empty for local")
	flags.StringVar(&conf.AssistantLLMAPIKey, "assistant-llm-api-key", "", "The external provider's API key: a secret, encrypted in the configuration, never logged nor returned by the API, given to the plugin on its stdin only")

	flags.StringVar(&conf.BindAddr, "http-bind-address", "localhost", "Bind HTTP monitor to this IP address")
	flags.StringVar(&conf.HttpPort, "http-port", "10001", "HTTP monitor to listen on this port")
	if runtime.GOOS == "darwin" {
		flags.StringVar(&conf.HttpRoot, "http-root", "/opt/replication-manager/share/dashboard", "Path to HTTP replication-monitor files")
	} else {
		flags.StringVar(&conf.HttpRoot, "http-root", "/usr/share/replication-manager/dashboard", "Path to HTTP replication-monitor files")
	}

	flags.BoolVar(&conf.HttpUseReact, "http-use-react", true, "Use React instead of Angular")
	flags.BoolVar(&conf.News, "news", true, "Show the News panel (Signal18 blog posts and announcements) on the cluster list: read from the panel shipped in this binary or a newer one the back office delivers in the -pull repository, never fetched from the Internet")
	flags.IntVar(&conf.HttpRefreshInterval, "http-refresh-interval", 4000, "Http refresh interval in ms")
	flags.IntVar(&conf.SessionLifeTime, "http-session-lifetime", 3600, "Http Session life time ")

	flags.StringVar(&conf.MailFrom, "mail-from", "mrm@localhost", "Alert email sender")
	flags.StringVar(&conf.MailTo, "mail-to", "", "Alert email recipients, separated by commas")
	flags.StringVar(&conf.MailSMTPAddr, "mail-smtp-addr", "localhost:25", "Alert email SMTP server address, in host:[port] format")
	flags.StringVar(&conf.MailSMTPUser, "mail-smtp-user", "", "SMTP user")
	flags.StringVar(&conf.MailSMTPPassword, "mail-smtp-password", "", "SMTP password")
	flags.BoolVar(&conf.MailSMTPTLSSkipVerify, "mail-smtp-tls-skip-verify", false, "Use TLS with skip verify")
	flags.IntVar(&conf.MailMaxPool, "mail-max-pool", 0, "Max pool of SMTP connection. 0 means no pool")
	flags.IntVar(&conf.MailTimeout, "mail-timeout", 5, "Mail timeout in seconds when using pool. 0 means no timeout, default 5")

	flags.BoolVar(&conf.PRXServersReadOnMaster, "proxy-servers-read-on-master", false, "Should RO route via proxies point to master")
	flags.BoolVar(&conf.PRXServersReadOnMasterNoSlave, "proxy-servers-read-on-master-no-slave", true, "Should RO route via proxies point to master when no more replicats")
	flags.BoolVar(&conf.PRXServersBackendCompression, "proxy-servers-backend-compression", false, "Proxy communicate with backends with compression")
	flags.IntVar(&conf.PRXServersBackendMaxReplicationLag, "proxy-servers-backend-max-replication-lag", 30, "Max lag to send query to read  backends ")
	flags.IntVar(&conf.PRXServersBackendMaxConnections, "proxy-servers-backend-max-connections", 1000, "Max connections on backends ")
	flags.StringVar(&conf.PRXServersChangeStateScript, "proxy-servers-state-change-script", "", "Proxy state change script")

	proxies.AddKindFlags(config.ConstProxyExternal, flags, conf)

	// the proxies under plugins/proxies: their kinds are registered by the init of their packages,
	// which Go runs before this package's (the import of plugins/proxies above)
	proxies.AddKindFlags(config.ConstProxyMaxscale, flags, conf)

	proxies.AddKindFlags(config.ConstProxyJanitor, flags, conf)

	// TODO: this seems dead code / unimplemented
	// start
	// The mysqlrouter-* flags were registered by no build (WithMySQLRouter was never set):
	// they stay unregistered in the one build (#2444), so no default secret
	// (mysqlrouter-pass) appears in any instance. The config fields remain.
	// end of dead code

	proxies.AddKindFlags(config.ConstProxySpider, flags, conf)
	proxies.AddKindFlags(config.ConstProxyHaproxy, flags, conf)
	proxies.AddKindFlags(config.ConstProxySqlproxy, flags, conf)
	proxies.AddKindFlags(config.ConstProxySphinx, flags, conf)

	proxies.AddKindFlags(config.ConstProxyMyProxy, flags, conf)

	proxies.AddKindFlags(config.ConstProxyConsul, flags, conf)

	flags.BoolVar(&conf.Spider, "spider", false, "Turn on spider detection")

	flags.IntVar(&conf.GraphiteCarbonPort, "graphite-carbon-port", 2003, "Graphite Carbon Metrics TCP & UDP port")
	flags.IntVar(&conf.GraphiteCarbonApiPort, "graphite-carbon-api-port", 10002, "Graphite Carbon API port")
	flags.IntVar(&conf.GraphiteCarbonServerPort, "graphite-carbon-server-port", 10003, "Graphite Carbon HTTP port")
	flags.IntVar(&conf.GraphiteCarbonLinkPort, "graphite-carbon-link-port", 7002, "Graphite Carbon Link port")
	flags.IntVar(&conf.GraphiteCarbonPicklePort, "graphite-carbon-pickle-port", 2004, "Graphite Carbon Pickle port")
	flags.IntVar(&conf.GraphiteCarbonPprofPort, "graphite-carbon-pprof-port", 7007, "Graphite Carbon Pickle port")
	flags.StringVar(&conf.GraphiteCarbonHost, "graphite-carbon-host", "127.0.0.1", "Graphite monitoring host")
	flags.BoolVar(&conf.GraphiteMetrics, "graphite-metrics", true, "Enable Graphite monitoring")
	flags.IntVar(&conf.GraphiteMetricsQueueLimit, "graphite-metrics-queue-limit", 100000, "Max metrics buffered in memory awaiting flush to the carbon sink. Oldest are dropped once exceeded (protects against unbounded growth when the sink is slow/unreachable). <= 0 falls back to this default, never unbounded")
	flags.BoolVar(&conf.GraphiteEmbedded, "graphite-embedded", true, "Enable Internal Graphite Carbon Server")
	flags.BoolVar(&conf.GraphiteWhitelist, "graphite-whitelist", true, "Enable Whitelist")
	flags.BoolVar(&conf.GraphiteBlacklist, "graphite-blacklist", false, "Enable Blacklist")
	flags.StringVar(&conf.GraphiteWhitelistTemplate, "graphite-whitelist-template", "minimal", "Graphite default template for whitelist (none | minimal | grafana | all)")
	//	flags.BoolVar(&conf.Heartbeat, "heartbeat-table", false, "Heartbeat for active/passive or multi mrm setup")
	flags.BoolVar(&conf.Arbitration, "arbitration-external", false, "Multi moninitor sas arbitration")
	flags.StringVar(&conf.ArbitrationSasSecret, "arbitration-external-secret", "", "Secret for arbitration")
	flags.StringVar(&conf.ArbitrationSasHosts, "arbitration-external-hosts", "https://arbitrator.cloud18.io", "Arbitrator address")
	flags.IntVar(&conf.ArbitrationSasUniqueId, "arbitration-external-unique-id", 0, "Unique replication-manager instance idententifier")
	flags.StringVar(&conf.ArbitrationPeerHosts, "arbitration-peer-hosts", "127.0.0.1:10001", "Peer replication-manager hosts http port")
	flags.BoolVar(&conf.ArbitrationMinorityFreeze, "arbitration-minority-freeze", false, "Hold FLUSH TABLES WITH READ LOCK on a minority master during split brain (blocks even SUPER writes; released when the split resolves) — true protection read_only cannot give on MariaDB")
	flags.StringVar(&conf.DBServersLocality, "db-servers-locality", "127.0.0.1", "List database servers that are in same network locality")
	flags.StringVar(&conf.ArbitrationFailedMasterScript, "arbitration-failed-master-script", "", "External script when a master lost arbitration during split brain")
	flags.IntVar(&conf.ArbitrationReadTimout, "arbitration-read-timeout", 800, "Read timeout for arbotration response in millisec don't woveload monitoring ticker in second")
	flags.IntVar(&conf.ArbitrationVerdictStreak, "arbitration-verdict-streak", 3, "Consecutive arbitrator answers of one kind, in monitoring ticks, before a cluster changes status (looser) or the minority fail-safe fires (unreachable, or an arbitrator without its store); a winner resets the count; 1 = act on every answer, as before; the default of 3 delays a real loss by that many ticks in exchange for immunity to one bad answer")

	flags.StringVar(&conf.SchedulerReceiverPorts, "scheduler-db-servers-receiver-ports", "4444", "Scheduler TCP port to send data to db node, if list port affection is modulo db nodes")
	flags.StringVar(&conf.SchedulerSenderPorts, "scheduler-db-servers-sender-ports", "", "Scheduler TCP port to receive data from db node, consume one port per transfert if not set, pick one available port")
	flags.BoolVar(&conf.SchedulerReceiverUseSSL, "scheduler-db-servers-receiver-use-ssl", false, "Listner to send data to db node is use SSL")
	flags.BoolVar(&conf.SchedulerBackupLogical, "scheduler-db-servers-logical-backup", true, "Schedule logical backup")
	flags.BoolVar(&conf.SchedulerBackupPhysical, "scheduler-db-servers-physical-backup", false, "Schedule physical backup")
	flags.BoolVar(&conf.SchedulerDatabaseLogs, "scheduler-db-servers-logs", false, "Schedule database logs fetching")
	flags.BoolVar(&conf.SchedulerDatabaseOptimize, "scheduler-db-servers-optimize", false, "Schedule database optimize")
	flags.BoolVar(&conf.SchedulerDatabaseAnalyze, "scheduler-db-servers-analyze", true, "Schedule database analyze")

	flags.IntVar(&conf.BackupConcurrentSlots, "backup-concurrent-slots", 1, "Number of backup slots available across all clusters. Logical and physical backups each consume one slot. 0 = unlimited.")

	flags.StringVar(&conf.BackupLogicalCron, "scheduler-db-servers-logical-backup-cron", "0 0 1 * * 6", "Logical backup cron expression represents a set of times, using 6 space-separated fields.")
	flags.StringVar(&conf.BackupPhysicalCron, "scheduler-db-servers-physical-backup-cron", "0 0 0 * * 0-4", "Physical backup cron expression represents a set of times, using 6 space-separated fields.")
	flags.StringVar(&conf.BackupDatabaseOptimizeCron, "scheduler-db-servers-optimize-cron", "0 0 3 1 * *", "Optimize cron expression represents a set of times, using 6 space-separated fields.")
	flags.StringVar(&conf.BackupDatabaseAnalyzeCron, "scheduler-db-servers-analyze-cron", "0 0 4 2 * *", "Analyze cron expression represents a set of times, using 6 space-separated fields.")
	flags.StringVar(&conf.BackupDatabaseLogCron, "scheduler-db-servers-logs-cron", "0 0/10 * * * *", "Logs backup cron expression represents a set of times, using 6 space-separated fields.")
	flags.BoolVar(&conf.SchedulerDatabaseLogsTableRotate, "scheduler-db-servers-logs-table-rotate", true, "Schedule rotate database system table logs")
	flags.StringVar(&conf.SchedulerDatabaseLogsTableRotateCron, "scheduler-db-servers-logs-table-rotate-cron", "0 0 0/6 * * *", "Logs table rotate cron expression represents a set of times, using 6 space-separated fields.")
	flags.IntVar(&conf.SchedulerMaintenanceDatabaseLogsTableKeep, "scheduler-db-servers-logs-table-keep", 12, "Keep this number of system table logs")
	flags.StringVar(&conf.SchedulerSLARotateCron, "scheduler-sla-rotate-cron", "0 0 0 1 * *", "SLA rotate cron expression represents a set of times, using 6 space-separated fields.")
	flags.BoolVar(&conf.SchedulerRollingRestart, "scheduler-rolling-restart", false, "Schedule rolling restart")
	flags.StringVar(&conf.SchedulerRollingRestartCron, "scheduler-rolling-restart-cron", "0 30 11 * * *", "Rolling restart cron expression represents a set of times, using 6 space-separated fields.")
	flags.BoolVar(&conf.SchedulerRollingReprov, "scheduler-rolling-reprov", false, "Schedule rolling reprov")
	flags.StringVar(&conf.SchedulerRollingReprovCron, "scheduler-rolling-reprov-cron", "0 30 10 * * 5", "Rolling reprov cron expression represents a set of times, using 6 space-separated fields.")
	flags.BoolVar(&conf.SchedulerRotatePasswords, "scheduler-rotate-passwords", false, "Schedule the rotation of the database and replication passwords (#2269): a credential set in a config file rotates only when a store keeps versions (monitoring-secret-versioning or a vault entry); a skipped run is a security state until a scheduled rotation succeeds")
	flags.StringVar(&conf.SchedulerRotatePasswordsCron, "scheduler-rotate-passwords-cron", "0 0 3 * * 0", "Password rotation cron expression represents a set of times, using 6 space-separated fields: once a week by default, Sunday 03:00")
	flags.BoolVar(&conf.SchedulerJobsSSH, "scheduler-jobs-ssh", false, "Schedule remote execution of dbjobs via ssh ")
	flags.StringVar(&conf.SchedulerJobsSSHCron, "scheduler-jobs-ssh-cron", "0 * * * * *", "Remote execution of dbjobs via ssh ")
	flags.StringVar(&conf.SchedulerJobsMode, "scheduler-jobs-mode", "api", "Job dispatch mode: api (dbjobs checks its tasks and reports through the API, nothing written in the database) or sql (dbjobs polls the replication_manager_schema.jobs table)")
	flags.StringVar(&conf.SchedulerJobsExecRemote, "scheduler-jobs-exec-remote", "", "Comma-separated list of tasks to force remote execution via dbjobs (e.g. mysqldump,optimize). Tasks not listed use their default mode.")
	flags.BoolVar(&conf.SchedulerAlertDisable, "scheduler-alert-disable", false, "Schedule to disable alerting")
	flags.StringVar(&conf.SchedulerAlertDisableCron, "scheduler-alert-disable-cron", "0 0 0 * * 0-4", "Disabling alert cron expression represents a set of times, using 6 space-separated fields.")
	flags.IntVar(&conf.SchedulerAlertDisableTime, "scheduler-alert-disable-time", 3600, "Time in seconds to disable alerting")
	flags.IntVar(&conf.JobLogBatchSize, "job-log-batch-size", 5, "Number of lines per API call for write-logs")

	flags.BoolVar(&conf.Backup, "backup", false, "Turn on Backup")
	flags.BoolVar(&conf.BackupLockDDL, "backup-lockddl", true, "Use mariadb backup stage")
	flags.IntVar(&conf.BackupLogicalLoadThreads, "backup-logical-load-threads", 2, "Number of threads to load database")
	flags.IntVar(&conf.BackupLogicalDumpThreads, "backup-logical-dump-threads", 2, "Number of threads to dump database")
	flags.BoolVar(&conf.BackupLogicalDumpSystemTables, "backup-logical-dump-system-tables", false, "Backup restore the mysql database")
	flags.StringVar(&conf.BackupLogicalType, "backup-logical-type", "mysqldump", "type of logical backup: river|mysqldump|mydumper")
	flags.IntVar(&conf.BackupLogicalRemotePickupTimeout, "backup-logical-remote-pickup-timeout", 300, "Seconds a logical backup run on the DB node (scheduler-jobs-exec-remote) waits for dbjobs to take it before it fails. 0 uses the default")
	flags.IntVar(&conf.BackupLogicalRemoteReportTimeout, "backup-logical-remote-report-timeout", 120, "Seconds a logical backup run on the DB node waits, once its stream ended, for dbjobs to report the exit code of the dump client. 0 uses the default")
	flags.IntVar(&conf.BackupLogicalRemoteArmTimeout, "backup-logical-remote-arm-timeout", 10, "Seconds dbjobs' receive-task request for a logical backup run on the DB node waits for the backup to be ready for its stream. 0 uses the default")
	flags.StringVar(&conf.BackupPhysicalType, "backup-physical-type", "xtrabackup", "type of physical backup: xtrabackup|mariabackup")
	flags.StringVar(&conf.BackupArchiveMode, "backup-archive-mode", "", "Restic archive backend: none, restic-local, restic-aws, restic-sftp (empty derives from legacy backup-restic flags)")
	flags.StringVar(&conf.BackupArchiveName, "backup-archive-name", "", "Archive of the cluster's archive list the backups go to (archive-1 to archive-x), empty for none")
	flags.BoolVar(&conf.BackupArchiveRemoveOriginal, "backup-archive-remove-original", false, "Remove the original logical/physical backup from the backup directory once its archive snapshot is verified to hold it; restores fetch it back from the archive")
	flags.BoolVar(&conf.BackupDiscovery, "backup-discovery", true, "List the logical backups placed in the servers' backup folders without metadata as candidates, at the server monitor's start; the Discover button runs a discovery whatever this setting, and the registered ones are checked for changes whatever it")
	flags.IntVar(&conf.BackupDiscoveryCandidateMax, "backup-discovery-candidate-max", config.ConstBackupDiscoveryCandidateMax, "Artifacts a backup discovery lists per server (the oldest dropped beyond, WARN0250); 0 or less: the default")
	flags.BoolVar(&conf.BackupVerification, "backup-verification", false, "Verify each logical backup (mysqldump) once it completes, at backup-verification-level")
	flags.StringVar(&conf.BackupVerificationLevel, "backup-verification-level", config.ConstBackupVerificationLevelIntegrity, "Backup verification level: integrity (read the backup as a restore would, no database) or restore (integrity, then a test restore on backup-verification-host)")
	flags.StringVar(&conf.BackupVerificationHost, "backup-verification-host", "", "Verification server (host:port) the restore level loads the backup into, outside the cluster")
	flags.StringVar(&conf.BackupVerificationCredential, "backup-verification-credential", "", "Verification server user:password")
	flags.IntVar(&conf.BackupVerificationTimeout, "backup-verification-timeout", 14400, "Seconds a test restore (restore level) may run before it is canceled: the load and the comparison; a replica of the cluster then stays in maintenance. 0 disables")
	flags.IntVar(&conf.BackupVerificationRunHistory, "backup-verification-run-history", config.ConstBackupVerificationRunHistory, "On-demand verification runs kept per backup in its run history (the oldest finished dropped first); 0 or less: the default")
	flags.BoolVar(&conf.BackupVerificationRegisteredProven, "backup-verification-registered-proven", true, "A registered backup (registered from a backup folder) is reseeded from only once proven: its last verification is a passed test restore of its current file. Off: refused only when its last verification of its current file failed")
	flags.BoolVar(&conf.BackupRestic, "backup-restic", false, "Use restic to archive and restore backups")
	flags.StringVar(&conf.BackupResticTags, "backup-restic-tags", "tenant,cluster,engine,version,backup-type,backup-tool", "Comma-separated restic tags or templates (e.g. cluster,backup-type,env:prod). Quote a tag to keep it literal.")
	flags.StringVar(&conf.BackupResticHost, "backup-restic-host", "", "Restic backup --host override. Empty uses restic default hostname (no alias).")
	flags.StringVar(&conf.BackupResticPurgeGroupBy, "backup-restic-purge-group-by", "host,paths", "Restic forget --group-by value (e.g. host,paths). Use 'default' for restic defaults, 'none' for no grouping.")
	flags.StringVar(&conf.BackupResticPurgeKeepTag, "backup-restic-purge-keep-tag", "", "Space-separated restic tags to keep during purge (e.g. env:prod). Quotes allow spaces; commas are preserved.")
	flags.StringVar(&conf.BackupResticPurgeHost, "backup-restic-purge-host", "", "Restic forget --host filter (comma/space separated).")
	flags.StringVar(&conf.BackupResticPurgeTag, "backup-restic-purge-tag", "", "Restic forget --tag filter (space-separated; commas preserved inside tags).")
	flags.StringVar(&conf.BackupResticPurgePath, "backup-restic-purge-path", "", "Restic forget --path filter (comma/space separated absolute paths).")
	flags.BoolVar(&conf.BackupResticPurgePrune, "backup-restic-purge-prune", true, "Run prune after forget.")
	flags.BoolVar(&conf.BackupResticPurgePruneCompact, "backup-restic-purge-prune-compact", false, "Restic prune --compact (when supported).")
	flags.StringVar(&conf.BackupResticPurgePruneMaxUnused, "backup-restic-purge-prune-max-unused", "", "Restic prune --max-unused size (e.g. 1G).")
	flags.StringVar(&conf.BackupResticPurgePruneMaxRepackSize, "backup-restic-purge-prune-max-repack-size", "", "Restic prune --max-repack-size (e.g. 1G).")
	flags.BoolVar(&conf.BackupResticPurgePruneRepackCacheableOnly, "backup-restic-purge-prune-repack-cacheable-only", false, "Restic prune --repack-cacheable-only.")
	flags.BoolVar(&conf.BackupResticPurgePruneRepackSmall, "backup-restic-purge-prune-repack-small", false, "Restic prune --repack-small.")
	flags.BoolVar(&conf.BackupResticPurgePruneRepackUncompressed, "backup-restic-purge-prune-repack-uncompressed", false, "Restic prune --repack-uncompressed.")
	flags.StringVar(&conf.BackupResticBinaryPath, "backup-restic-binary-path", "/usr/bin/restic", "Path to restic binary")
	flags.StringVar(&conf.BackupResticAwsAccessKeyId, "backup-restic-aws-access-key-id", "admin", "Restic backup AWS key id")
	flags.StringVar(&conf.BackupResticAwsAccessSecret, "backup-restic-aws-access-secret", "secret", "Restic backup AWS key sercret")
	flags.StringVar(&conf.BackupResticAwsRegion, "backup-restic-aws-region", "", "Restic backup AWS region (empty = AWS SDK default)")
	flags.StringVar(&conf.BackupResticAwsEndpoint, "backup-restic-aws-endpoint", "", "Restic backup AWS endpoint (empty = AWS SDK default)")
	flags.StringVar(&conf.BackupResticAwsBucket, "backup-restic-aws-bucket", "", "Restic backup AWS bucket (empty uses repository URL)")
	flags.StringVar(&conf.BackupResticAwsPrefix, "backup-restic-aws-prefix", "", "Restic backup AWS prefix inside the bucket")
	flags.BoolVar(&conf.BackupResticRepoAppendCluster, "backup-restic-repo-append-cluster", true, "Append cluster name to restic repository path")
	flags.StringVar(&conf.BackupResticAdditionalEnv, "backup-restic-additional-env", "", "Optional restic env vars (comma/space separated KEY or KEY=VALUE). AWS_* entries apply only for S3 repos. In double quotes, only \\\\ and \\\" are escapes.")
	flags.StringVar(&conf.BackupResticLocalRepository, "backup-restic-local-repository", "", "Restic local repository path. Empty by default to use repo per cluster in datadir/backups/archive/<clustername>")
	flags.StringVar(&conf.BackupResticRepository, "backup-restic-repository", "s3:https://minio.crm.ovh-fr-2.signal18.cloud18.io/backups", "Restic backend repository")
	flags.StringVar(&conf.BackupResticPassword, "backup-restic-password", "secret", "Restic backend password")
	flags.BoolVar(&conf.BackupResticAws, "backup-restic-aws", false, "Restic will archive to s3 or to datadir/backups/archive")
	flags.IntVar(&conf.BackupWriteStallTimeout, "backup-write-stall-timeout", 300, "Seconds with no bytes written to the backup output before a logical backup is aborted (dead/hung backup volume). 0 disables. This is a stall timeout, not a cap on total backup time. Set it above mydumper's quiet startup (lock wait, metadata and chunk planning before the first file) so a healthy slow start is not mistaken for a stall.")
	flags.IntVar(&conf.BackupWriteStallLeakGrace, "backup-write-stall-leak-grace", 60, "Seconds to wait for a SIGKILLed stalled logical backup to unwind before leaking it (a process wedged in uninterruptible sleep on a hard-hung mount cannot be freed). 0 or unset uses the 60s default.")
	flags.IntVar(&conf.BackupResticTimeout, "backup-restic-timeout", 7200, "Restic operation timeout in seconds")
	flags.IntVar(&conf.BackupResticDumpTimeout, "backup-restic-dump-timeout", 0, "Timeout in seconds for restic dump operations (0 uses backup-restic-timeout)")
	flags.IntVar(&conf.BackupResticDirMode, "backup-restic-dir-mode", 700, "Restic directory permissions (octal, e.g. 700)")
	flags.IntVar(&conf.BackupResticFileMode, "backup-restic-file-mode", 600, "Restic file permissions (octal, e.g. 600)")
	flags.BoolVar(&conf.BackupResticPurgeOldestOnDiskSpace, "backup-restic-purge-oldest-on-disk-space", true, "Restic will purge oldest backup when disk space is critically low")
	flags.IntVar(&conf.BackupResticPurgeOldestOnDiskThreshold, "backup-restic-purge-oldest-on-disk-threshold", 0, "Restic will purge oldest backup when disk space used is above this percentage. 0 means use backup-disk-threshold-crit value")
	flags.StringVar(&conf.BackupResticReseedStrategy, "backup-restic-reseed-strategy", "auto", "Restic reseed strategy: auto (prefer mount when FUSE is available; mysqldump may stream via dump), restore (extract to disk), dump (stream single file), mount (FUSE filesystem)")
	flags.StringVar(&conf.BackupResticReseedTempDir, "backup-restic-reseed-temp-dir", "", "Temporary directory for restic reseed operations (empty = cluster datadir/backup/restic_temp/<snapshot_id>)")
	flags.IntVar(&conf.BackupResticMetadataExtractorConcurrency, "backup-restic-metadata-extractor-concurrency", 2, "Number of concurrent restic snapshot metadata extractions")
	flags.StringVar(&conf.BackupResticMountDir, "backup-restic-mount-dir", "", "Base directory for restic FUSE mounts. Empty uses <working-dir>/<cluster>/mount to avoid permission issues. Relative paths resolve under <working-dir>/<cluster>/mount.")
	flags.StringVar(&conf.BackupResticMountTargetDir, "backup-restic-mount-target-dir", "", "Restic mount target directory. Empty uses default mount path.")
	flags.StringVar(&conf.BackupResticMountHost, "backup-restic-mount-host", "", "Restic mount host filter (comma-separated).")
	flags.StringVar(&conf.BackupResticMountTag, "backup-restic-mount-tag", "", "Restic mount tag filter (space-separated; commas preserved inside tags).")
	flags.StringVar(&conf.BackupResticMountPath, "backup-restic-mount-path", "", "Restic mount path filter (comma-separated absolute paths).")
	flags.StringVar(&conf.BackupResticMountPathTemplate, "backup-restic-mount-path-template", "", "Restic mount path templates (comma-separated).")
	flags.StringVar(&conf.BackupResticMountTimeTemplate, "backup-restic-mount-time-template", "", "Restic mount time template (Go time layout).")
	flags.BoolVar(&conf.BackupResticMountAllowOther, "backup-restic-mount-allow-other", true, "Allow other users to access restic mount.")
	flags.BoolVar(&conf.BackupResticMountNoDefaultPermissions, "backup-restic-mount-no-default-permissions", false, "Ignore default permission handling for restic mount.")
	flags.BoolVar(&conf.BackupResticMountOwnerRoot, "backup-restic-mount-owner-root", false, "Force root ownership for restic mount.")
	flags.BoolVar(&conf.BackupResticMountNoLock, "backup-restic-mount-no-lock", true, "Disable restic repository locking during mount.")
	flags.IntVar(&conf.BackupResticMountVerbose, "backup-restic-mount-verbose", 0, "Restic mount verbosity level (0-3).")
	flags.BoolVar(&conf.BackupResticMountQuiet, "backup-restic-mount-quiet", false, "Enable restic mount quiet mode.")
	flags.BoolVar(&conf.BackupResticMountRecoveryEnabled, "backup-restic-mount-recovery-enabled", true, "Enable restic mount recovery on startup (cleanup stale mounts).")
	flags.BoolVar(&conf.BackupResticReseedCleanup, "backup-restic-reseed-cleanup", true, "Automatically cleanup temporary files after restic reseed")
	flags.IntVar(&conf.BackupResticReseedTimeout, "backup-restic-reseed-timeout", 3600, "Timeout in seconds for restic reseed operations")
	flags.BoolVar(&conf.BackupResticAllowUnsafeMount, "backup-restic-allow-unsafe-mount", false, "Allow using a restic mount created by another process (unsafe)")
	flags.BoolVar(&conf.BackupResticAutoInit, "backup-restic-auto-init", false, "Automatically initialize fresh local and S3 restic repositories on first use. Does not apply to SFTP repositories.")
	flags.StringVar(&conf.BackupResticS3Mode, "backup-restic-s3-mode", "auto", "Restic S3 source-of-truth selector: auto (prefer new fields, fall back to legacy URL), new (use bucket/prefix/endpoint fields only), legacy (use backup-restic-repository URL only)")
	flags.BoolVar(&conf.BackupStreaming, "backup-streaming", false, "Backup streaming to cloud ")
	flags.BoolVar(&conf.BackupStreamingDebug, "backup-streaming-debug", false, "Debug mode for streaming to cloud ")
	flags.StringVar(&conf.BackupStreamingAwsAccessKeyId, "backup-streaming-aws-access-key-id", "admin", "Backup AWS key id")
	flags.StringVar(&conf.BackupStreamingAwsAccessSecret, "backup-streaming-aws-access-secret", "secret", "Backup AWS key secret")
	flags.StringVar(&conf.BackupStreamingEndpoint, "backup-streaming-endpoint", "https://minio.crm.ovh-fr-2.signal18.cloud18.io/", "Backup AWS endpoint")
	flags.StringVar(&conf.BackupStreamingRegion, "backup-streaming-region", "eu-west-1", "Backup AWS region (the Cloud18 storage's region; it signs the requests and names its SSO role)")
	flags.StringVar(&conf.BackupStreamingBucket, "backup-streaming-bucket", "repman", "Bucket of the backups folder mount, and of the S3 archives whose bucket is not set: the cluster's folder in it holds backups/ and archive/<name>/ side by side, under the instance's URI on Cloud18 and the SSO user's folder on the Cloud18 SSO")
	flags.StringVar(&conf.BackupStreamingProvider, "backup-streaming-provider", "", "S3 provider of the cluster (its S3 providers) the backups folder mount uses; empty with backup-streaming on: one is added from the backup-streaming-* values and set here")

	//flags.StringVar(&conf.BackupResticStoragePolicy, "backup-restic-storage-policy", "--prune --keep-last 10 --keep-hourly 24 --keep-daily 7 --keep-weekly 52 --keep-monthly 120 --keep-yearly 102", "Restic keep backup policy")
	flags.IntVar(&conf.BackupKeepLast, "backup-keep-last", 10, "Keep this number of last recent backup. Zero value will be omitted from the policy")
	flags.IntVar(&conf.BackupKeepHourly, "backup-keep-hourly", 1, "Keep this number of hourly backup. Zero value will be omitted from the policy")
	flags.IntVar(&conf.BackupKeepDaily, "backup-keep-daily", 1, "Keep this number of daily backup. Zero value will be omitted from the policy")
	flags.IntVar(&conf.BackupKeepWeekly, "backup-keep-weekly", 4, "Keep this number of weekly backup. Zero value will be omitted from the policy")
	flags.IntVar(&conf.BackupKeepMonthly, "backup-keep-monthly", 12, "Keep this number of monthly backup. Zero value will be omitted from the policy")
	flags.IntVar(&conf.BackupKeepYearly, "backup-keep-yearly", 2, "Keep this number of yearly backup. Zero value will be omitted from the policy")

	flags.StringVar(&conf.BackupKeepWithin, "backup-keep-within", "", "Only for compatible version. Keep this duration of last recent backup, example '2y5m7d3h'.  Empty value will be omitted from the policy")
	flags.StringVar(&conf.BackupKeepWithinHourly, "backup-keep-within-hourly", "", "Only for compatible version. Keep this duration of hourly backup, example '2y5m7d3h'. Empty value will be omitted from the policy")
	flags.StringVar(&conf.BackupKeepWithinDaily, "backup-keep-within-daily", "", "Only for compatible version. Keep this duration of daily backup, example '2y5m7d3h'. Empty value will be omitted from the policy")
	flags.StringVar(&conf.BackupKeepWithinWeekly, "backup-keep-within-weekly", "", "Only for compatible version. Keep this duration of weekly backup, example '2y5m7d3h'. Empty value will be omitted from the policy")
	flags.StringVar(&conf.BackupKeepWithinMonthly, "backup-keep-within-monthly", "", "Only for compatible version. Keep this duration of monthly backup, example '2y5m7d3h'. Empty value will be omitted from the policy")
	flags.StringVar(&conf.BackupKeepWithinYearly, "backup-keep-within-yearly", "", "Only for compatible version. Keep this duration of yearly backup, example '2y5m7d3h'. Empty value will be omitted from the policy")
	flags.StringVar(&conf.BackupKeepTagPolicies, "backup-keep-tag-policies", "trigger:binlogs keep-within=1d", "Tagged purge policies: the snapshots carrying a tag kept by their own keep values, counted apart from backup-keep-* (the default policy), rules separated by ';', e.g. 'trigger:binlogs keep-within=1d; trigger:snapback keep-last=1'. An archive's purge-policies replaces them")
	flags.StringVar(&conf.BackupArchivePurgeTrigger, "backup-archive-purge-trigger", config.ConstArchivePurgeAfterBackup, "When the attached archive is asked to apply the retention policy (backup-keep-*): after-backup (each backup it receives) or schedule (scheduler-archive-purge-cron, needs monitoring-scheduler)")
	flags.StringVar(&conf.BackupArchivePurgeCron, "scheduler-archive-purge-cron", "0 0 * * * *", "Archive purge cron expression, 6 space-separated fields, with backup-archive-purge-trigger schedule")

	flags.StringVar(&conf.BackupSaveScript, "backup-save-script", "", "Customized backup save script")
	flags.StringVar(&conf.BackupLoadScript, "backup-load-script", "", "Customized backup load script")
	flags.StringVar(&conf.BackupLogicalPostScript, "backup-logical-post-script", "", "Customized backup post script location. Params: <clustername> <hostname> <port> <backup-path>")
	flags.StringVar(&conf.BackupPhysicalPostScript, "backup-physical-post-script", "", "Customized backup post script location. Params: <clustername> <hostname> <port> <backup-path>")
	flags.BoolVar(&conf.CompressBackups, "compress-backups", true, "Compress backups (on by default; set to false to keep them uncompressed)")
	flags.StringVar(&conf.CompressBackupsLogical, "compress-backups-logical", "auto", "Compression for logical backups: auto|true|false (auto uses compress-backups)")
	flags.StringVar(&conf.CompressBackupsPhysical, "compress-backups-physical", "auto", "Compression for physical backups: auto|true|false (auto uses compress-backups)")
	flags.IntVar(&conf.CompressBackupsCompressionLevel, "compress-backups-compression-level", 6, "Compression level for pgzip (1=fastest, 9=best compression, 6=default)")
	flags.IntVar(&conf.CompressBackupsParallelBlocks, "compress-backups-parallel-blocks", 16, "Number of parallel blocks for pgzip decompression (higher=faster but more memory)")
	flags.IntVar(&conf.CompressBackupsDecompressBufferSize, "compress-backups-decompress-buffer-size", 250000, "Block size for pgzip decompression")
	flags.BoolVar(&conf.BackupReseedRemoteDecompress, "backup-reseed-remote-decompress", false, "Decompress backup on remote server during reseed (send compressed stream)")
	flags.BoolVar(&conf.BackupSplitMysqlUser, "backup-split-mysql-user", false, "To split mysql user in backup")
	flags.BoolVar(&conf.BackupRestoreMysqlUser, "backup-restore-mysql-user", true, "Restore mysql user alongside with backup")
	flags.BoolVar(&conf.BackupCheckFreeSpace, "backup-check-size", true, "To check free space before processing backup")
	flags.IntVar(&conf.BackupDiskTresholdWarn, "backup-disk-treshold-warn", 85, "Warning threshold for used disk in percentage")
	flags.IntVar(&conf.BackupDiskTresholdCrit, "backup-disk-treshold-crit", 95, "Critical threshold for used space in percentage. If disk usage is above this value, backup will be skipped")
	flags.BoolVar(&conf.BackupEstimateSize, "backup-estimate-size", false, "To estimate size of backup before processing backup")
	flags.IntVar(&conf.BackupGrowthPercentage, "backup-growth-percentage", 50, "Percentage of growth according to last backup to check required space. 0 means no growth from last backup. Default 50 percent growth")
	flags.IntVar(&conf.BackupEstimateSizePercentage, "backup-estimate-size-percentage", 150, "Size ratio estimation for backup using information schema data and index size. Default 150 (50 percent bigger than size from query)")
	flags.BoolVar(&conf.BackupEncryption, "backup-encryption", false, "Encrypt newly created local backup artifacts (OpenSSL AES-256-CBC format) with the database root password (db-servers-credential)")
	flags.BoolVar(&conf.BackupKeepUntilValid, "backup-keep-until-valid", false, "Backup will rename previous backup to .old before removing after new backup valid")
	flags.BoolVar(&conf.BackupSnapshot, "backup-snapshot", false, "Volume snapshots of the database servers' data volume: take, list, delete, snapback (off-switch)")
	flags.StringVar(&conf.BackupSnapshotPlugin, "backup-snapshot-plugin", config.ConstSnapshotPluginZFS, "Volume snapshot plugin: zfs, lvm, or an external plugin (backup-snapshot-script, when set, replaces it)")
	flags.StringVar(&conf.BackupSnapshotTarget, "backup-snapshot-target", "", "The volume to snapshot: a ZFS dataset (pool/dataset) or an LVM volume (vg/lv); empty finds the one holding the server's files")
	flags.IntVar(&conf.BackupSnapshotKeep, "backup-snapshot-keep", config.ConstSnapshotKeepDefault, "Volume snapshots taken by replication-manager kept per server, the oldest pruned after each snapshot (1 to 64)")
	flags.StringVar(&conf.BackupSnapshotLVMSize, "backup-snapshot-lvm-size", "20%ORIGIN", "Copy-on-write space of an LVM snapshot of a thick volume: a size (10G) or extents (20%ORIGIN); a thin volume takes none")
	flags.StringVar(&conf.BackupSnapshotScript, "backup-snapshot-script", "", "Client script run on the replication-manager host for every volume snapshot action, in place of the plugin: action as first argument, context in REPMAN_SNAPSHOT_* variables")
	flags.IntVar(&conf.BackupSnapshotTimeout, "backup-snapshot-timeout", 1800, "Seconds a volume snapshot action may run before it is stopped")
	flags.BoolVar(&conf.BackupSnapshotUnmount, "backup-snapshot-unmount", true, "Unmount the server's file systems on the database host around the snapback of an external snapshot plugin (off: the plugin or a client handles them)")
	flags.StringVar(&conf.BackupMyDumperPath, "backup-mydumper-path", "", "Path to mydumper binary")
	flags.StringVar(&conf.BackupMyLoaderPath, "backup-myloader-path", "", "Path to myloader binary")
	flags.StringVar(&conf.BackupMyLoaderOptions, "backup-myloader-options", config.DefaultBackupMyLoaderOptions, "Extra options")
	flags.StringVar(&conf.BackupMyDumperOptions, "backup-mydumper-options", "--chunk-filesize=1000 --compress --less-locking --verbose=3 --triggers --routines --events --trx-consistency-only --kill-long-queries", "Extra options")
	flags.StringVar(&conf.BackupMyDumperRegex, "backup-mydumper-regex", `^(?!(sys\.|performance_schema\.|information_schema\.|replication_manager_schema\.jobs|mysql\.gtid_slave_pos$))`, "Mydumper regex for backup")
	flags.BoolVar(&conf.BackupMyDumperStream, "backup-mydumper-stream", false, "Enable mydumper stream mode to produce a single file")
	flags.StringVar(&conf.BackupMyDumperStreamFormat, "backup-mydumper-stream-format", "", "Mydumper stream format (passed to --stream when set)")
	flags.StringVar(&conf.BackupMyDumperStreamFile, "backup-mydumper-stream-file", "", "Base filename for mydumper stream output")
	flags.StringVar(&conf.BackupMysqldumpPath, "backup-mysqldump-path", "", "Path to mysqldump binary")
	flags.StringVar(&conf.BackupMysqldumpOptions, "backup-mysqldump-options", "--hex-blob --single-transaction --verbose --all-databases --routines=true --triggers=true --system=all", "Extra options")
	flags.StringVar(&conf.BackupMysqlbinlogPath, "backup-mysqlbinlog-path", "", "Path to mysqlbinlog binary")
	flags.StringVar(&conf.BackupMysqlclientPath, "backup-mysqlclient-path", "", "Path to mysql client binary")
	flags.StringVar(&conf.BackupMysqlclientOptions, "backup-mysqlclient-options", "--batch", "Extra options of the client that loads a logical backup. --force lets the load go on after an error: never used by the direct reseed from the primary")
	flags.BoolVar(&conf.BackupMysqldumpSplitDump, "backup-mysqldump-splitdump", false, "Split mysqldump output using splitdump")
	flags.StringVar(&conf.BackupSplitdumpFileSize, "backup-splitdump-file-size", "1G", "Max file size before sharding splitdump output (e.g. 16MiB, 1G; 0 disables sharding)")
	flags.BoolVar(&conf.BackupSplitdumpCreateDatabases, "backup-splitdump-create-databases", true, "Auto-create databases before splitdump restore (server-orchestrated)")
	flags.StringVar(&conf.BackupMytopPath, "backup-mytop-path", "", "Path to mytop binary")
	flags.StringVar(&conf.BackupGottyClientPath, "backup-gotty-client-path", "", "Path to gotty client binary")
	flags.StringVar(&conf.TtyShareBinaryPath, "tty-share-binary-path", "", "Path to tty-share binary")
	flags.StringVar(&conf.ReplicationManagerCliPath, "replication-manager-cli-path", "", "Path to replication-manager-cli binary")
	flags.BoolVar(&conf.BackupRestoreVersionStrict, "backup-restore-version-strict", false, "During restore, check backup version against tools version. False will just issue a warning. True will abort restore")
	flags.BoolVar(&conf.BackupRestoreDefinerStrict, "backup-restore-definer-strict", false, "During restore, fail closed when an incompatible DEFINER clause is encountered. False (default) applies non-strict fallback and continues.")

	flags.BoolVar(&conf.BackupBinlogs, "backup-binlogs", false, "Archive binlogs")
	flags.IntVar(&conf.BackupBinlogsKeep, "backup-binlogs-keep", 10, "Number of master binlog to keep")
	flags.IntVar(&conf.BackupReconcileInterval, "backup-reconcile-interval", 600, "Backup metadata reconciliation ticker interval (0=disabled)")
	flags.BoolVar(&conf.BackupReconcileAutoCleanup, "backup-reconcile-auto-cleanup", false, "Automatically cleanup orphaned metadata during reconciliation")

	//Using mysqlbinlog for PRO since it's using opensvc and k8s
	if WithProvisioning == "ON" {
		flags.StringVar(&conf.BinlogCopyMode, "binlog-copy-mode", "mysqlbinlog", "Method for backing up binlogs: mysqlbinlog|ssh|gomysql|script (old value 'client' will be treated same as 'mysqlbinlog')")
	} else {
		flags.StringVar(&conf.BinlogCopyMode, "binlog-copy-mode", "ssh", "Method for backing up binlogs: mysqlbinlog|ssh|gomysql|script (old value 'client' will be treated same as 'mysqlbinlog')")
	}

	flags.StringVar(&conf.BinlogCopyScript, "binlog-copy-script", "", "Script filename for backing up binlogs")

	flags.StringVar(&conf.BinlogRotationScript, "binlog-rotation-script", "", "Script filename triggered by binlogs rotation")
	flags.StringVar(&conf.BinlogParseMode, "binlog-parse-mode", "gomysql", "Method for parsing binlogs: mysqlbinlog|gomysql")

	flags.BoolVar(&conf.ProvBinaryInTarball, "prov-db-binary-in-tarball", false, "Add prov-db-binary-tarball-name binaries to init tarball")
	flags.StringVar(&conf.ProvBinaryTarballName, "prov-db-binary-tarball-name", "mysql-8.0.17-macos10.14-x86_64.tar.gz", "Name of binary tarball to put in tarball")

	flags.BoolVar(&conf.OptimizeUseSQL, "optimize-use-sql", true, "Orchetrate optimize table via SQL not via database job using mysqlcheck")
	flags.BoolVar(&conf.AnalyzeUseSQL, "analyze-use-sql", true, "Orchetrate analyze table via SQL not via database job using mysqlcheck")
	flags.BoolVar(&conf.AnalyzeUsePersistent, "analyze-use-persistent", true, "Use 'PERSISTENT FOR' for analyze table")

	flags.StringVar(&conf.ProvIops, "prov-db-disk-iops", "300", "Rnd IO/s in for micro service VM")
	flags.StringVar(&conf.ProvIopsLatency, "prov-db-disk-iops-latency", "0.002", "IO latency in s")
	flags.StringVar(&conf.ProvCores, "prov-db-cpu-cores", "1", "Number of cpu cores for the micro service VM")
	flags.BoolVar(&conf.ProvDBConfig, "prov-db-config", WithProvisioning == "ON", "Enable configurator config tracking and deployment to database servers. When false, dbjobs skips config refresh and no config is pushed to databases. Default: true for PRO, false for OSC.")
	flags.BoolVar(&conf.ProvDbUpgradeMajorReprov, "prov-db-upgrade-major-reprov", false, "Rolling upgrade across a major release: provision each node again from scratch on the new release and reseed it from the master (rolling reprov) instead of restarting it on its data directory with mariadb-upgrade. A downgrade across a major always reprovisions (#1862)")
	flags.BoolVar(&conf.ProvOrchestratorDeploymentUpgradeOnStart, "prov-orchestrator-deployment-upgrade-on-start", true, "On each node (re)start during a rolling restart/upgrade, re-render and push the full deployment (service config: image, resources/cgroup cap, run_args, env) to the orchestrator BEFORE start, so the recreated container/pod comes up on the current config instead of the last-provisioned one. Covers the resource cap; also lets an unpinned image tag roll forward on restart (intended). On by default; set false to keep rolling restart deployment-neutral.")
	flags.BoolVar(&conf.ProvDBApplyDynamicConfig, "prov-db-apply-dynamic-config", false, "Dynamic database config change")
	flags.BoolVar(&conf.ProvAppDynamicResource, "prov-app-dynamic-resource", false, "Apply an app resize (prov-app-memory/cpu-cores/units) live instead of a reprovision: the container cgroup moves on the orchestrator (OpenSVC v3 pg update, cap on the slice when prov-db-docker-run-args-limit is off), the app configurator re-renders and the app's reload task runs; off by default")
	flags.BoolVar(&conf.AppConfigInSection, "app-config-in-section", true, "Save each app as a [[saved-<cluster>.apps]] entry of the cluster's config, through the config save (the config repo, the event log replayed by the peers); an apps/<app>.toml file is migrated into it at the start and kept as <app>.toml.migrated. Off: one apps/<app>.toml file per app, as before")
	flags.BoolVar(&conf.ProvDBDynamicResource, "prov-db-dynamic-resource", false, "Apply system-resource resizes (prov-db-memory/cpu/io) live via SET GLOBAL instead of a restart, for the dynamically-settable variables (buffer pool, max_session_mem_used, io capacity, ...); off by default")
	flags.StringVar(&conf.ProvDBResourceAlign, "prov-db-resource-align", "plan", "Align the DB container memory CAP (cgroup --memory) to the DBU tier, ABOVE the MySQL config memory (prov-db-memory drives my.cnf) so mariadbd has headroom and is not OOM-killed. 'plan' (default): cap from prov-service-plan-dbu; 'up': cap from the max-axis DBU (coherence/debug); 'off': cap = prov-db-memory (legacy). prov-db-memory itself is never changed.")
	flags.StringVar(&conf.ProvDBDynamicResizePolicy, "prov-db-dynamic-resize-policy", "scale-speed", "WHEN a live memory resize (prov-db-dynamic-resource) is applied: 'scale-speed' (default) applies as saturation dictates, throttled by the prov-db-scale-*-speed timeframe; 'daily-time' defers the live memory resize to the fixed daily clock time prov-db-dynamic-resize-daily-time, so any InnoDB buffer-pool-resize stall is contained to an off-peak hour. CPU/IO tuning is unaffected (no stall).")
	flags.StringVar(&conf.ProvDBDynamicResizeDailyTime, "prov-db-dynamic-resize-daily-time", "03:00", "Daily clock time HH:MM (24h, server-local) at which the live memory resize is applied when prov-db-dynamic-resize-policy=daily-time.")
	flags.IntVar(&conf.ProvDBOvercommitPct, "prov-db-overcommit-pct", 50, "COMMERCIAL scalability-up barrier (per cluster): the max percent the dynamic resource change may AUTO-grow the client's plan before a manual plan raise is required -- the client accepts auto-scaling up to plan x (1 + pct/100) (e.g. 50 = up to x1.5). Not a technical cap formula; enforced by ResourceManager.CanGrowBeyondPlan. Default 50.")
	flags.IntVar(&conf.ProvDBUndercommitPct, "prov-db-undercommit-pct", 50, "COMMERCIAL scalability-down floor (per cluster), the pendant of prov-db-overcommit-pct: the max percent the dynamic resource change may AUTO-shrink the client's resources UNDER the plan -- down to floor(plan x (1 - pct/100)) DBU per node, never under 1 DBU (e.g. 50 = down to x0.5). Not a technical formula; enforced by ResourceManager.UndercommitFloorDBU. Default 50.")
	flags.IntVar(&conf.ProvDBCapSafetyPct, "prov-db-cap-safety-pct", 15, "HIGH-water margin (per cluster, per axis): a server is OVER a reference when it consumes at least (1 - pct/100) of it. Drives raise-resources (consumed vs per-server CONFIG) and cap-up (consumed vs PLAN). Default 15 (over at 85%).")
	flags.IntVar(&conf.ProvDBCapShrinkPct, "prov-db-cap-shrink-pct", 50, "LOW-water margin (per cluster, per axis): a server is UNDER a reference when it consumes at most (pct/100) of it. Drives shrink-resources (consumed vs per-server CONFIG) and cap-down (consumed vs PLAN). The dead-band between shrink-pct and (100 - safety-pct) is status quo (anti-flap). Default 50 (under at 50%).")
	flags.StringVar(&conf.ScaleUpConfigInPlanSpeed, "prov-db-scale-up-config-in-plan-speed", "1m", "Client-settable scale SPEED: how long a server's config saturation must persist before repman scales its resources UP within the plan. A duration; default 1m is the current (fastest) behaviour.")
	flags.StringVar(&conf.ScaleDownConfigInPlanSpeed, "prov-db-scale-down-config-in-plan-speed", "5m", "Client-settable scale SPEED: how long a server's config under-use must persist before repman scales its resources DOWN within the plan. A duration; default 5m (slower than up, to avoid thrashing).")
	flags.StringVar(&conf.ScaleUpPlanSpeed, "prov-db-scale-up-plan-speed", "30m", "Client-settable scale SPEED: how long consumption must persist against the PLAN before repman raises the plan (cap up). Commercial, so slower than in-plan; default 30m.")
	flags.StringVar(&conf.ScaleDownPlanSpeed, "prov-db-scale-down-plan-speed", "1h", "Client-settable scale SPEED: how long under-use must persist against the PLAN before repman lowers the plan (cap down). Most conservative (don't yo-yo the billed plan); default 1h.")
	flags.BoolVar(&conf.MonitoringSystemResources, "monitoring-system-resources", true, "Enable the system-level resource sensor: bind each service's pg cgroup read-only into the jobs/sidecar container (/svc-cgroup) so the sensor measures the whole-service consumed system resources (mem/cpu/io) and repman derives the units per domain (DBU for databases, APU for apps, ...); on by default (disable if a bad bind blocks container start on an unexpected cgroup layout)")
	flags.StringVar(&conf.ProvDBDynamicResourceCanChangeScript, "prov-db-dynamic-resource-can-change-script", "", "Client-overridable feasibility check run BEFORE a live resource resize; prints its verdict on stdout: 'yes' (resize possible in place), 'no' (not possible, keep current size), or 'migration' (not in place, needs relocating the instance to a host with capacity); resource values and direction via env; empty means always yes")
	flags.StringVar(&conf.ProvDBDynamicResourceChangeScript, "prov-db-dynamic-resource-change-script", "", "Client-overridable hook called to resize the four provisioned resources (mem/cpu/disk/io) of a running server live (cgroup/disk/io), for orchestrators without a native resize API (on-premise, localhost, slapos); resource values and direction are passed via env; empty disables it")
	flags.StringVar(&conf.ProvPlanIncreaseScript, "prov-plan-increase-script", "", "Client-overridable hook fired PER CLUSTER when the client RAISES a unit's plan/contract (ChangePlanUnits, DBU or APU). Non-zero exit REFUSES the increase; empty = always allowed. Args: unit from to cluster; also via env REPMAN_PLAN_UNIT/FROM/TO.")
	flags.StringVar(&conf.ProvDBResourceRaisedOverPlanScript, "prov-db-resource-raised-over-plan-script", "", "Client-overridable hook fired PER SERVICE when the dynamic resize raises a server's resource PAST its plan (the borrow: cgroup cap = plan + borrow). Non-zero exit VETOES the over-plan grow; empty = allowed. Args: host port cluster; plan/target/borrow DBU-per-node via env REPMAN_PLAN_DBU/TARGET_DBU/BORROW_DBU.")
	flags.BoolVar(&conf.ProvDBForceWriteConfig, "prov-db-force-write-config", false, "Force write to config files without Signal18 header on provision")
	flags.BoolVar(&conf.ProvDBConfigSingleFile, "prov-db-config-single-file", false, "Database configuration in one file: the configurator's tags merged into conf.d/replication-manager.cnf (their fragments kept in replication-manager.d), the options the server's config check found unknown left out; off: one conf.d fragment per tag (#1495). Taken at the next configuration push and restart")
	flags.BoolVar(&conf.ProvDBConfigSeriesFilter, "prov-db-config-series-filter", true, "Database configuration by release series: the options the server's release series does not know (its embedded option list, by the server's version) are left out of its rendered configuration, its preserved files included, with a config state for each preserved value left out; off: the configuration is rendered unfiltered, as before #2696. Taken at the next configuration push and restart")
	flags.BoolVar(&conf.ProvDBConfigPreserve, "prov-db-config-preserve", true, "Preserve values in config files. If set to false, the 99_preserved.cnf will not be copied to the config.tar.gz")
	flags.StringVar(&conf.ProvDBHttpProxy, "prov-db-http-proxy", "", "HTTP(S) proxy the database containers use for HTTP and HTTPS (the S3 engine, ColumnStore and DuckDB storage), for an infrastructure whose containers cannot reach IPv4 directly (IPv6 only): one URL (http://[2001:db8::1]:3128), or node=URL pairs separated by commas, one per orchestrator node (each database uses its node's proxy). Written as http_proxy/https_proxy in the database container's environment at the next service definition push and restart. Empty: no proxy")
	flags.StringVar(&conf.ProvDBNoProxy, "prov-db-no-proxy", "", "With prov-db-http-proxy: more names, domains (.example.com) and ranges (2001:db8::/32) the database containers reach without the proxy, comma separated; localhost, 127.0.0.1, ::1 and the orchestrator's service names (.svc.<cluster>) are always excluded")
	flags.StringVar(&conf.ProvDbS3Provider, "prov-db-s3-provider", "", "S3 provider of the cluster (its S3 providers) that backs the MariaDB S3 storage engine (db tag s3) of the database nodes: its endpoint, region, bucket and keys are written in engine_s3.cnf. The S3 variables are read at start only: a change asks for a restart of the databases. Empty: no backend, the connection lines stay commented")
	flags.StringVar(&conf.ProvDBConfigPreserveVars, "prov-db-config-preserve-vars", "", "List of preserved options separated by semicolon (opt1;opt2=val2;opt3). Allow hard code by adding value e.g. innodb_data_home_dir=/var/lib/mysql")
	flags.StringVar(&conf.ProvTags, "prov-db-tags", "semisync,row,innodb,noquerycache,threadpool,slow,pfs,docker,linux,readonly,diskmonitor,sqlerror,compressbinlog", "playbook configuration tags")
	flags.StringVar(&conf.ProvDomain, "prov-db-domain", "0", "Config domain id for the cluster")
	flags.StringVar(&conf.ProvMem, "prov-db-memory", "4G", "Database container memory, value with unit e.g. 256M, 1G")
	flags.StringVar(&conf.ProvMemSharedPct, "prov-db-memory-shared-pct", "threads:10,innodb:45,myisam:4,aria:8,rocksdb:1,tokudb:0,s3:1,archive:1,querycache:0,tidesdb:1,pfs:4,fscache:20,columnstore:20,duckdb:10", "% of prov-db-memory per buffer; columnstore and duckdb count only when their db tag (mcs, duckdb) loads the engine, and are taken from innodb (kept at 10 at least)")
	flags.StringVar(&conf.ProvMemThreadedPct, "prov-db-memory-threaded-pct", "tmp:70,join:20,sort:10", "% memory allocted per threads")
	flags.StringVar(&conf.ProvDisk, "prov-db-disk-size", config.DefaultProvDiskSize, "Database container disk size, value with unit e.g. 20G, 100G")
	flags.IntVar(&conf.ProvExpireLogDays, "prov-db-expire-log-days", 5, "Keep binlogs that nunmber of days")
	flags.IntVar(&conf.ProvBinlogTotalSizePct, "prov-db-binlog-total-size-pct", 25, "max_binlog_total_size written by the configurator (template env SVC_CONF_ENV_MAX_BINLOG_TOTAL_SIZE, MariaDB 11.4+): the binary logs a database server keeps, as a % of prov-db-disk-size, never under 2G")
	flags.IntVar(&conf.ProvReplicationParallelThreads, "prov-db-replication-parallel-threads", 32, "slave_parallel_threads written by the configurator (template env SVC_CONF_ENV_SLAVE_PARALLEL_THREADS). Parallel apply workers run on the thread pool: their count is the concurrency needed to absorb network and commit latency, NOT the number of cores. Default 32.")
	flags.IntVar(&conf.ProvReplicationDomainParallelThreads, "prov-db-replication-domain-parallel-threads", 0, "slave_domain_parallel_threads written by the configurator (template env SVC_CONF_ENV_SLAVE_DOMAIN_PARALLEL_THREADS): max workers one replication domain may take from the pool. 0 (default, MariaDB's default) = no per-domain cap -- the right value for a single-master cluster; set it only on multi-source/multi-domain topologies (pool / number of domains).")
	flags.IntVar(&conf.ProvMaxConnections, "prov-db-max-connections", 1000, "Max database connections")
	flags.StringVar(&conf.ProvProxTags, "prov-proxy-tags", "masterslave,docker,linux,noreadwritesplit", "playbook configuration tags wsrep,multimaster,masterslave")
	// the configurator tags of the app types: the filtersets of each type's moduleset
	flags.StringVar(&conf.ProvPostgresTags, "prov-postgres-tags", "", "Configurator tags of the PostgreSQL apps")
	flags.StringVar(&conf.ProvPhpTags, "prov-php-tags", "", "Configurator tags of the PHP apps")
	flags.StringVar(&conf.ProvManticoreTags, "prov-manticore-tags", "", "Configurator tags of the Manticore apps (columnar, rowwise, notextsearch...)")
	flags.StringVar(&conf.ProvClickhouseTags, "prov-clickhouse-tags", "", "Configurator tags of the ClickHouse apps")
	flags.StringVar(&conf.ProvElasticsearchTags, "prov-elasticsearch-tags", "", "Configurator tags of the Elasticsearch apps (nosource, keywordonly, bestcompression...)")
	flags.StringVar(&conf.ProvKafkaTags, "prov-kafka-tags", "", "Configurator tags of the Kafka apps")
	flags.StringVar(&conf.ProvValkeyTags, "prov-valkey-tags", "", "Configurator tags of the Valkey apps")
	flags.StringVar(&conf.ProvMemcachedTags, "prov-memcached-tags", "", "Configurator tags of the Memcached apps")
	flags.StringVar(&conf.ProvRabbitmqTags, "prov-rabbitmq-tags", "", "Configurator tags of the RabbitMQ apps")
	flags.StringVar(&conf.ProvProxDisk, "prov-proxy-disk-size", config.DefaultProvDiskSize, "Proxy container disk size, value with unit e.g. 20G, 100G")
	flags.StringVar(&conf.ProvProxCores, "prov-proxy-cpu-cores", "1", "Cpu cores ")
	flags.StringVar(&conf.ProvProxMem, "prov-proxy-memory", "1G", "Proxy container memory, value with unit e.g. 256M, 1G")
	flags.IntVar(&conf.ProvProxyApu, "prov-proxy-apu", 2, "Per-proxy APU reservation (technical resource contract; 1 APU = 1 core / 1GB / 10GB, no IOPS). The proxy contribution to the cluster APU contract is prov-proxy-apu x number of proxies; apps add their own APU reservation from their own config. Default 2 (2 cores / 2GB / 20GB per proxy).")
	flags.StringVar(&conf.ProvServicePlanRegistry, "prov-service-plan-registry", "https://docs.google.com/spreadsheets/d/e/2PACX-1vQClXknRapJZ4bRSId_aa5zUrbFDZmmc6GiV3n7-tPyQJispqqnSJj6lMaJxoJv5pOC9Ktj8ywWdGX6/pub?gid=0&single=true&output=csv", "URL to csv service plan list")
	//	flags.StringVar(&conf.ProvServicePlanRegistry, "prov-service-plan-registry", "http://gsx2json.com/api?id=130326CF_SPaz-flQzCRPE-w7FjzqU1NqbsM7MpIQ_oU&sheet=1&columns=false", "URL to json service plan list")
	flags.StringVar(&conf.ProvServicePlan, "prov-service-plan", "", "Cluster plan")
	flags.IntVar(&conf.ProvServicePlanDbu, "prov-service-plan-dbu", 0, "Per-cluster DBU service plan = the SUM of the deployment plans (Σ prov-db-dbu over the DB nodes). Materialized/recomputed each tick -- the real cluster contract number readers use (GUI/API/GWARN016). The client moves the per-node prov-db-dbu, not this, so it never re-locks in /etc.")
	flags.IntVar(&conf.ProvDbDbu, "prov-db-dbu", 2, "Per-node DBU reservation (technical resource contract; 1 DBU = 1 core / 4GB / 20GB / 1000 IOPS). All DB nodes are identical, so the cluster DBU contract = prov-db-dbu x number of nodes. Client-controlled (dynamic layer), the DBU configurator moves it. Default 2 (2 cores / 8GB / 80GB / 2000 IOPS per node).")
	flags.IntVar(&conf.ProvDbBku, "prov-db-bku", 6, "Per-cluster BKU reservation, the backup unit plan (1 BKU = 20 GB of backup disk, nothing else; accounted per cluster, never per node). Backup storage above the plan is over-commit: billed, never blocked. Local BKU = the cluster's local backup (the repman backups directory on the local pool); remote BKU = what is archived on S3/SFTP (restic), billed at its own price.")
	flags.IntVar(&conf.ProvGatewayUnits, "prov-gateway-units", 0, "Gateway network plan of the cluster in GWU (cloud18-marketplace-gwu-unit-mbit Mb/s each); 0 = the plan follows the gateway capacity divided by the clusters present on it; a value pins it")
	flags.IntVar(&conf.ProvServicePlanApu, "prov-service-plan-apu", 4, "Per-cluster APU service plan = the SUM of the deployment plans (proxies at prov-proxy-apu + apps at their own config). Materialized/recomputed each tick -- the real cluster contract number readers use (GUI/API/GWARN016). The client moves the per-deployment reservations, not this. 1 APU = 1 core / 1GB / 10GB, no IOPS.")
	flags.IntVar(&conf.ProvServicePlanBpu, "prov-service-plan-bpu", 1, "Service plan in Public-network/Bandwidth Units (BPU reservation contract; public network capacity, maps to cloud18-infra-public-bandwidth). Default 1.")
	flags.IntVar(&conf.ProvServicePlanBku, "prov-service-plan-bku", 1, "Service plan in Backup Units (BKU reservation contract; storage/backup profile, disk-dominant). Default 1.")
	flags.StringVar(&conf.ResourceManagerRatioDBU, "resource-manager-ratio-dbu", cluster.DefaultRatioDBU, "What one DBU (Database Unit) is made of: cores=,mem=,disk=,iops= (mem in m/g, disk in g/t). The ONE source of the ratio, for the resource manager, the billing and the dashboard")
	flags.StringVar(&conf.ResourceManagerRatioAPU, "resource-manager-ratio-apu", cluster.DefaultRatioAPU, "What one APU (Application Unit, proxies and apps) is made of: cores=,mem=,disk= (no iops)")
	flags.StringVar(&conf.ResourceManagerRatioBKU, "resource-manager-ratio-bku", cluster.DefaultRatioBKU, "What one BKU/BAU (storage unit) is made of: disk= only")
	flags.Float64Var(&conf.ResourceManagerInfraQuotaPct, "resource-manager-infra-quota-pct", 90, "Share of the physical metal (0-100) repman's ResourceManager may allocate, protecting non-repman workloads on the agent. Default 90.")
	flags.Float64Var(&conf.ResourceManagerInfraCpuCores, "resource-manager-infra-cpu-cores", 0, "ResourceManager infra capacity override: total CPU cores. 0 = unset (use the monitored value).")
	flags.Float64Var(&conf.ResourceManagerInfraMemoryMB, "resource-manager-infra-memory-mb", 0, "ResourceManager infra capacity override: total memory in MB. 0 = unset (use the monitored value).")
	flags.Float64Var(&conf.ResourceManagerInfraDiskGB, "resource-manager-infra-disk-gb", 0, "ResourceManager infra capacity override: total disk in GB. 0 = unset (use the monitored value).")
	flags.Float64Var(&conf.ResourceManagerSmtGain, "resource-manager-smt-gain", 1, "Throughput of a physical core with all its SMT threads busy, relative to one thread (hyperthreading gain, e.g. 1.15). On a node whose agent reports more threads than cores, the capacity counts cores x gain and a DBU core gets threads-per-core / gain logical CPUs of quota, so a DBU core delivers a real core. 1 or less = SMT not accounted (capacity in physical cores, quota 1 CPU per core)")
	flags.Float64Var(&conf.ResourceManagerInfraIops, "resource-manager-infra-iops", 0, "ResourceManager infra capacity override: total IOPS. 0 = unset (use the monitored/calibrated value).")
	flags.Float64Var(&conf.ResourceManagerInfraNetworkMbps, "resource-manager-infra-network-mbps", 0, "ResourceManager infra capacity override: total public network bandwidth in Mbps (the BPU axis). 0 = unset (use the monitored value).")
	flags.Float64Var(&conf.ResourceManagerDiscoveredCpuCores, "resource-manager-discovered-cpu-cores", 0, "ResourceManager infra capacity discovered from the agents: total CPU cores (x SMT gain). Written by replication-manager, not an override.")
	flags.Float64Var(&conf.ResourceManagerDiscoveredMemoryMB, "resource-manager-discovered-memory-mb", 0, "ResourceManager infra capacity discovered from the agents: total memory in MB. Written by replication-manager, not an override.")
	flags.IntVar(&conf.ResourceManagerDiscoveredInterval, "resource-manager-discovered-interval", 3600, "Seconds between two readings of the agents' capacity into resource-manager-discovered-*, on its own timer (not the monitoring loop); after a start it is read as soon as the agents are, then every interval. A change applies without a restart. 0 = never.")
	flags.BoolVar(&conf.ProvSerialized, "prov-serialized", false, "Disable concurrent provisionning")
	flags.StringVar(&conf.ProvDBClientBasedir, "prov-db-client-basedir", "/usr/bin", "Path to database client binary")
	flags.StringVar(&conf.ProvDBBinaryBasedir, "prov-db-binary-basedir", "/usr/local/mysql/bin", "Path to mysqld binary")
	flags.StringVar(&conf.ProvDBBinaryLogName, "prov-db-binary-log-name", "binlog", "Prov DB Binary Log Name")

	flags.BoolVar(&conf.Test, "test", false, "Enable non regression tests")
	flags.BoolVar(&conf.TestInjectTraffic, "test-inject-traffic", false, "Inject some database traffic via proxy")
	flags.BoolVar(&conf.TestInjectTrafficStaging, "test-inject-traffic-staging", false, "Inject some database traffic via proxy to staging")
	flags.StringVar(&conf.InjectTrafficMode, "inject-traffic-mode", "dml", "Pseudo-GTID / traffic marker format: dml (DEFAULT since 3.1.43: a single-row REPLACE, a ROW event flashback can reverse; table created once via the proxy so it replicates ahead of the writes) or ddl (CREATE OR REPLACE VIEW: self-contained, greppable for positional rejoin, but every marker is a non-flashbackable binlog event -- tests and positional replication only, forced anyway by force-slave-no-gtid-mode; WARN0230 while in use)")
	flags.IntVar(&conf.SysbenchTime, "sysbench-time", 100, "Time to run benchmark")
	flags.IntVar(&conf.SysbenchThreads, "sysbench-threads", 4, "Number of threads to run benchmark")
	flags.StringVar(&conf.SysbenchTest, "sysbench-test", "oltp_read_write", "oltp_read_write|tpcc|oltp_read_only|oltp_update_index|oltp_update_non_index")
	flags.IntVar(&conf.SysbenchScale, "sysbench-scale", 1, "Number of warehouse")
	flags.IntVar(&conf.SysbenchTables, "sysbench-tables", 1, "Number of tables")
	flags.BoolVar(&conf.SysbenchV1, "sysbench-v1", false, "v1 get different syntax")
	flags.BoolVar(&conf.SysbenchForcePK, "sysbench-force-pk", true, "Force primary key in sysbench tables")
	flags.StringVar(&conf.SysbenchBinaryPath, "sysbench-binary-path", "/usr/bin/sysbench", "Sysbench Wrapper in test mode")

	// The orchestrator defaults of the install profile (one build, #2444): opensvc with pro,
	// onpremise otherwise; prov-orchestrator-cluster empty outside pro, as when it was not registered.
	if WithOpenSVC == "ON" {
		flags.StringVar(&conf.ProvOrchestratorEnable, "prov-orchestrator-enable", "opensvc,kube,onpremise,local", "seprated list of orchestrator ")
		flags.StringVar(&conf.ProvOrchestrator, "prov-orchestrator", "opensvc", "onpremise|opensvc|kube|slapos|local")
		flags.StringVar(&conf.ProvOrchestratorCluster, "prov-orchestrator-cluster", "local", "The orchestrated cluster used in FQDNS")
	} else {
		flags.StringVar(&conf.ProvOrchestrator, "prov-orchestrator", "onpremise", "onpremise|opensvc|kube|slapos|local")
		flags.StringVar(&conf.ProvOrchestratorEnable, "prov-orchestrator-enable", "onpremise,local", "seprated list of orchestrator ")
		flags.StringVar(&conf.ProvOrchestratorCluster, "prov-orchestrator-cluster", "", "The orchestrated cluster used in FQDNS")
	}

	flags.StringVar(&conf.SlapOSDBPartitions, "slapos-db-partitions", "", "List databases slapos partitions path")
	flags.StringVar(&conf.SlapOSProxySQLPartitions, "slapos-proxysql-partitions", "", "List proxysql slapos partitions path")
	flags.StringVar(&conf.SlapOSHaProxyPartitions, "slapos-haproxy-partitions", "", "List haproxy slapos partitions path")
	flags.StringVar(&conf.SlapOSMaxscalePartitions, "slapos-maxscale-partitions", "", "List maxscale slapos partitions path")
	flags.StringVar(&conf.SlapOSShardProxyPartitions, "slapos-shardproxy-partitions", "", "List spider slapos partitions path")
	flags.StringVar(&conf.SlapOSSphinxPartitions, "slapos-sphinx-partitions", "", "List sphinx slapos partitions path")
	flags.StringVar(&conf.ProvDbProvisionPreScript, "prov-db-provision-pre-script", "", "Script run on the replication-manager host before the provision of a database: args host port user cluster, credentials and context in the environment; a failure cancels the action; empty: none")
	flags.StringVar(&conf.ProvDbProvisionPostScript, "prov-db-provision-post-script", "", "Script run on the replication-manager host after the provision of a database (formerly prov-db-bootstrap-script): args host port user cluster, credentials and context in the environment; a failure opens a state, the action stays done; empty: none")
	flags.StringVar(&conf.ProvDbUnprovisionPreScript, "prov-db-unprovision-pre-script", "", "Script run on the replication-manager host before the unprovision of a database: args host port user cluster, credentials and context in the environment; a failure cancels the action; empty: none")
	flags.StringVar(&conf.ProvDbUnprovisionPostScript, "prov-db-unprovision-post-script", "", "Script run on the replication-manager host after the unprovision of a database (formerly prov-db-cleanup-script): args host port user cluster, credentials and context in the environment; a failure opens a state, the action stays done; empty: none")
	flags.StringVar(&conf.ProvDbStartPreScript, "prov-db-start-pre-script", "", "Script run on the replication-manager host before the start of a database: args host port user cluster, credentials and context in the environment; a failure cancels the action; empty: none")
	flags.StringVar(&conf.ProvDbStartPostScript, "prov-db-start-post-script", "", "Script run on the replication-manager host after the start of a database (formerly prov-db-start-script): args host port user cluster, credentials and context in the environment; a failure opens a state, the action stays done; empty: none")
	flags.StringVar(&conf.ProvDbStopPreScript, "prov-db-stop-pre-script", "", "Script run on the replication-manager host before the stop of a database: args host port user cluster, credentials and context in the environment; a failure cancels the action; empty: none")
	flags.StringVar(&conf.ProvDbStopPostScript, "prov-db-stop-post-script", "", "Script run on the replication-manager host after the stop of a database (formerly prov-db-stop-script): args host port user cluster, credentials and context in the environment; a failure opens a state, the action stays done; empty: none")
	flags.StringVar(&conf.ProvDbRestartPreScript, "prov-db-restart-pre-script", "", "Script run on the replication-manager host before the restart of a database: args host port user cluster, credentials and context in the environment; a failure cancels the action; empty: none")
	flags.StringVar(&conf.ProvDbRestartPostScript, "prov-db-restart-post-script", "", "Script run on the replication-manager host after the restart of a database: args host port user cluster, credentials and context in the environment; a failure opens a state, the action stays done; empty: none")
	flags.StringVar(&conf.ProvDbFreezePreScript, "prov-db-freeze-pre-script", "", "Script run on the replication-manager host before the freeze of a database: args host port user cluster, credentials and context in the environment; a failure cancels the action; empty: none")
	flags.StringVar(&conf.ProvDbFreezePostScript, "prov-db-freeze-post-script", "", "Script run on the replication-manager host after the freeze of a database: args host port user cluster, credentials and context in the environment; a failure opens a state, the action stays done; empty: none")
	flags.StringVar(&conf.ProvDbUnfreezePreScript, "prov-db-unfreeze-pre-script", "", "Script run on the replication-manager host before the unfreeze of a database: args host port user cluster, credentials and context in the environment; a failure cancels the action; empty: none")
	flags.StringVar(&conf.ProvDbUnfreezePostScript, "prov-db-unfreeze-post-script", "", "Script run on the replication-manager host after the unfreeze of a database: args host port user cluster, credentials and context in the environment; a failure opens a state, the action stays done; empty: none")
	flags.StringVar(&conf.ProvDbUpdateConfigPreScript, "prov-db-update-config-pre-script", "", "Script run on the replication-manager host before the update-config of a database: args host port user cluster, credentials and context in the environment; a failure cancels the action; empty: none")
	flags.StringVar(&conf.ProvDbUpdateConfigPostScript, "prov-db-update-config-post-script", "", "Script run on the replication-manager host after the update-config of a database: args host port user cluster, credentials and context in the environment; a failure opens a state, the action stays done; empty: none")
	flags.StringVar(&conf.ProvDbUpgradePreScript, "prov-db-upgrade-pre-script", "", "Script run on the replication-manager host before the upgrade of a database: args host port user cluster, credentials and context in the environment; a failure cancels the action; empty: none")
	flags.StringVar(&conf.ProvDbUpgradePostScript, "prov-db-upgrade-post-script", "", "Script run on the replication-manager host after the upgrade of a database: args host port user cluster, credentials and context in the environment; a failure opens a state, the action stays done; empty: none")
	flags.StringVar(&conf.ProvProxyProvisionPreScript, "prov-proxy-provision-pre-script", "", "Script run on the replication-manager host before the provision of a proxy: args host port user cluster, credentials and context in the environment; a failure cancels the action; empty: none")
	flags.StringVar(&conf.ProvProxyProvisionPostScript, "prov-proxy-provision-post-script", "", "Script run on the replication-manager host after the provision of a proxy (formerly prov-proxy-bootstrap-script): args host port user cluster, credentials and context in the environment; a failure opens a state, the action stays done; empty: none")
	flags.StringVar(&conf.ProvProxyUnprovisionPreScript, "prov-proxy-unprovision-pre-script", "", "Script run on the replication-manager host before the unprovision of a proxy: args host port user cluster, credentials and context in the environment; a failure cancels the action; empty: none")
	flags.StringVar(&conf.ProvProxyUnprovisionPostScript, "prov-proxy-unprovision-post-script", "", "Script run on the replication-manager host after the unprovision of a proxy (formerly prov-proxy-cleanup-script): args host port user cluster, credentials and context in the environment; a failure opens a state, the action stays done; empty: none")
	flags.StringVar(&conf.ProvProxyStartPreScript, "prov-proxy-start-pre-script", "", "Script run on the replication-manager host before the start of a proxy: args host port user cluster, credentials and context in the environment; a failure cancels the action; empty: none")
	flags.StringVar(&conf.ProvProxyStartPostScript, "prov-proxy-start-post-script", "", "Script run on the replication-manager host after the start of a proxy (formerly prov-proxy-start-script): args host port user cluster, credentials and context in the environment; a failure opens a state, the action stays done; empty: none")
	flags.StringVar(&conf.ProvProxyStopPreScript, "prov-proxy-stop-pre-script", "", "Script run on the replication-manager host before the stop of a proxy: args host port user cluster, credentials and context in the environment; a failure cancels the action; empty: none")
	flags.StringVar(&conf.ProvProxyStopPostScript, "prov-proxy-stop-post-script", "", "Script run on the replication-manager host after the stop of a proxy (formerly prov-proxy-stop-script): args host port user cluster, credentials and context in the environment; a failure opens a state, the action stays done; empty: none")
	flags.StringVar(&conf.ProvAppProvisionPreScript, "prov-app-provision-pre-script", "", "Script run on the replication-manager host before the provision of an app: args host port user cluster, credentials and context in the environment; a failure cancels the action; empty: none")
	flags.StringVar(&conf.ProvAppProvisionPostScript, "prov-app-provision-post-script", "", "Script run on the replication-manager host after the provision of an app: args host port user cluster, credentials and context in the environment; a failure opens a state, the action stays done; empty: none")
	flags.StringVar(&conf.ProvAppUnprovisionPreScript, "prov-app-unprovision-pre-script", "", "Script run on the replication-manager host before the unprovision of an app: args host port user cluster, credentials and context in the environment; a failure cancels the action; empty: none")
	flags.StringVar(&conf.ProvAppUnprovisionPostScript, "prov-app-unprovision-post-script", "", "Script run on the replication-manager host after the unprovision of an app: args host port user cluster, credentials and context in the environment; a failure opens a state, the action stays done; empty: none")
	flags.StringVar(&conf.ProvAppStartPreScript, "prov-app-start-pre-script", "", "Script run on the replication-manager host before the start of an app: args host port user cluster, credentials and context in the environment; a failure cancels the action; empty: none")
	flags.StringVar(&conf.ProvAppStartPostScript, "prov-app-start-post-script", "", "Script run on the replication-manager host after the start of an app: args host port user cluster, credentials and context in the environment; a failure opens a state, the action stays done; empty: none")
	flags.StringVar(&conf.ProvAppStopPreScript, "prov-app-stop-pre-script", "", "Script run on the replication-manager host before the stop of an app: args host port user cluster, credentials and context in the environment; a failure cancels the action; empty: none")
	flags.StringVar(&conf.ProvAppStopPostScript, "prov-app-stop-post-script", "", "Script run on the replication-manager host after the stop of an app: args host port user cluster, credentials and context in the environment; a failure opens a state, the action stays done; empty: none")
	flags.StringVar(&conf.ProvAppRestartPreScript, "prov-app-restart-pre-script", "", "Script run on the replication-manager host before the restart of an app: args host port user cluster, credentials and context in the environment; a failure cancels the action; empty: none")
	flags.StringVar(&conf.ProvAppRestartPostScript, "prov-app-restart-post-script", "", "Script run on the replication-manager host after the restart of an app: args host port user cluster, credentials and context in the environment; a failure opens a state, the action stays done; empty: none")
	flags.StringVar(&conf.ProvAppUpdateConfigPreScript, "prov-app-update-config-pre-script", "", "Script run on the replication-manager host before the update-config of an app: args host port user cluster, credentials and context in the environment; a failure cancels the action; empty: none")
	flags.StringVar(&conf.ProvAppUpdateConfigPostScript, "prov-app-update-config-post-script", "", "Script run on the replication-manager host after the update-config of an app: args host port user cluster, credentials and context in the environment; a failure opens a state, the action stays done; empty: none")
	flags.StringVar(&conf.ProvAppReloadPreScript, "prov-app-reload-pre-script", "", "Script run on the replication-manager host before the reload of an app: args host port user cluster, credentials and context in the environment; a failure cancels the action; empty: none")
	flags.StringVar(&conf.ProvAppReloadPostScript, "prov-app-reload-post-script", "", "Script run on the replication-manager host after the reload of an app: args host port user cluster, credentials and context in the environment; a failure opens a state, the action stays done; empty: none")
	flags.StringVar(&conf.ProvHostProvisionPreScript, "prov-host-provision-pre-script", "", "Script run on the replication-manager host before the provision of a host (VM): args host port user cluster, credentials and context in the environment; a failure cancels the action; empty: none")
	flags.StringVar(&conf.ProvHostProvisionPostScript, "prov-host-provision-post-script", "", "Script run on the replication-manager host after the provision of a host (VM): args host port user cluster, credentials and context in the environment; a failure opens a state, the action stays done; empty: none")
	flags.StringVar(&conf.ProvHostUnprovisionPreScript, "prov-host-unprovision-pre-script", "", "Script run on the replication-manager host before the unprovision of a host (VM): args host port user cluster, credentials and context in the environment; a failure cancels the action; empty: none")
	flags.StringVar(&conf.ProvHostUnprovisionPostScript, "prov-host-unprovision-post-script", "", "Script run on the replication-manager host after the unprovision of a host (VM): args host port user cluster, credentials and context in the environment; a failure opens a state, the action stays done; empty: none")
	flags.StringVar(&conf.ProvHostStartPreScript, "prov-host-start-pre-script", "", "Script run on the replication-manager host before the start of a host (VM): args host port user cluster, credentials and context in the environment; a failure cancels the action; empty: none")
	flags.StringVar(&conf.ProvHostStartPostScript, "prov-host-start-post-script", "", "Script run on the replication-manager host after the start of a host (VM): args host port user cluster, credentials and context in the environment; a failure opens a state, the action stays done; empty: none")
	flags.StringVar(&conf.ProvHostStopPreScript, "prov-host-stop-pre-script", "", "Script run on the replication-manager host before the stop of a host (VM): args host port user cluster, credentials and context in the environment; a failure cancels the action; empty: none")
	flags.StringVar(&conf.ProvHostStopPostScript, "prov-host-stop-post-script", "", "Script run on the replication-manager host after the stop of a host (VM): args host port user cluster, credentials and context in the environment; a failure opens a state, the action stays done; empty: none")
	flags.StringVar(&conf.ProvHostRebootPreScript, "prov-host-reboot-pre-script", "", "Script run on the replication-manager host before the reboot of a host (VM): args host port user cluster, credentials and context in the environment; a failure cancels the action; empty: none")
	flags.StringVar(&conf.ProvHostRebootPostScript, "prov-host-reboot-post-script", "", "Script run on the replication-manager host after the reboot of a host (VM): args host port user cluster, credentials and context in the environment; a failure opens a state, the action stays done; empty: none")
	flags.StringVar(&conf.ProvDbActionScript, "prov-db-action-script", "", "Client script that replaces the action step (restart, upgrade, reprovision, apply-config) of a database in the cluster action workflow; args: action member host port cluster, credentials in the environment")
	flags.StringVar(&conf.ProvProxyActionScript, "prov-proxy-action-script", "", "Client script that replaces the action step of a proxy in the cluster action workflow; args: action member host port cluster, credentials in the environment")
	flags.StringVar(&conf.ProvAppActionScript, "prov-app-action-script", "", "Client script that replaces the action step of an app in the cluster action workflow; args: action member host port cluster, credentials in the environment")
	flags.BoolVar(&conf.ProvDbStartFetchConfig, "prov-db-start-fetch-config", true, "Fetch configuration from configurator on DB start")
	flags.BoolVar(&conf.ProvProxyStartFetchConfig, "prov-proxy-start-fetch-config", true, "Fetch configuration from configurator on Proxy start")
	flags.BoolVar(&conf.ProvProxySingleFailover, "prov-proxy-single-failover", true, "A cluster's only proxy is placed for failover on its agent then the other proxy and database agents, restarted on another node when its node is lost (#2289)")

	flags.BoolVar(&conf.OnPremiseSSH, "onpremise-ssh", false, "Connect to host via SSH using user private key")
	flags.StringVar(&conf.OnPremiseSSHPrivateKey, "onpremise-ssh-private-key", "", "Private key for ssh if none use the user HOME directory")
	flags.IntVar(&conf.OnPremiseSSHPort, "onpremise-ssh-port", 22, "Connect to host via SSH using ssh port")
	flags.StringVar(&conf.OnPremiseSSHCredential, "onpremise-ssh-credential", "root:", "User:password for ssh if no password using current user private key")
	flags.StringVar(&conf.OnPremiseSSHStartDbScript, "onpremise-ssh-start-db-script", "", "Run via ssh a custom script to start database")
	flags.StringVar(&conf.OnPremiseSSHStartProxyScript, "onpremise-ssh-start-proxy-script", "", "Run via ssh a custom script to start Proxy")
	flags.StringVar(&conf.OnPremiseSSHStopProxyScript, "onpremise-ssh-stop-proxy-script", "", "Run via ssh a custom script to stop Proxy")
	flags.StringVar(&conf.OnPremiseSSHDbJobScript, "onpremise-ssh-db-job-script", "", "Run via ssh a custom script to execute database jobs")
	flags.StringVar(&conf.OnPremiseSSHUpgradeDbScript, "onpremise-ssh-upgrade-db-script", "", "Run via ssh a custom script to upgrade database version")

	// Proxmox VE orchestrator (prov-orchestrator = "proxmox", listed in prov-orchestrator-enable):
	// the on-premise SSH service operations plus the VM of each database server (design 10.4)
	flags.StringVar(&conf.ProxmoxAPIURL, "proxmox-api-url", "", "Proxmox VE API endpoint, https://host:8006")
	flags.StringVar(&conf.ProxmoxAPIToken, "proxmox-api-token", "", "Proxmox VE API token user@realm!tokenid=secret (a secret: encrypted in the config, never logged)")
	flags.BoolVar(&conf.ProxmoxAPIInsecure, "proxmox-api-insecure", false, "Accept the Proxmox VE API certificate without verification (a lab only)")
	flags.StringVar(&conf.ProvOrchestratorScript, "prov-orchestrator-script", "", "Executable of the script orchestrator: <script> <action> <kind> <host> <port> <cluster>, secrets in its environment only")
	flags.IntVar(&conf.ProvOrchestratorScriptTimeout, "prov-orchestrator-script-timeout", 600, "Seconds one run of the orchestrator executable may take (provision, unprovision, host provision, host start, stop and reboot); the other actions a third of it")
	flags.StringVar(&conf.ProvOrchestratorScriptEnv, "prov-orchestrator-script-env", "", "KEY=VALUE,KEY=VALUE added to the orchestrator executable's environment, never a secret")
	flags.StringVar(&conf.ProvDbHostVmids, "prov-db-host-vmids", "", "The VM under each database server, host=node/vmid pairs comma separated (db1=pve1/101,db2=pve2/102)")
	flags.StringVar(&conf.ProvDbHostTemplate, "prov-db-host-template", "", "The Proxmox template (node/vmid) a database server's VM is cloned from at its provisioning when the server has no VM in prov-db-host-vmids; empty: no VM is created")
	flags.StringVar(&conf.ProvProxyHostTemplate, "prov-proxy-host-template", "", "The Proxmox template (node/vmid) a proxy's VM is cloned from at its provisioning when the proxy has no VM in prov-db-host-vmids; empty: no VM is created, the proxies run on hosts you provide over SSH")
	flags.StringVar(&conf.ProvDbHostImageURL, "prov-db-host-image-url", config.DefaultProvDbHostImageURL, "The cloud image a missing template (prov-db-host-template, prov-proxy-host-template) is built from, downloaded by Proxmox VE 8.4+ into a storage with the import content type")
	flags.StringVar(&conf.ProvDbHostImageChecksum, "prov-db-host-image-checksum", config.DefaultProvDbHostImageChecksum, "The SHA-512 of prov-db-host-image-url, verified by Proxmox at the download; required: an image whose checksum is not verified is never used")
	flags.BoolVar(&conf.ProvDbRollingUpgradeHost, "prov-db-rolling-upgrade-host", false, "Rolling upgrade reboots the host (VM) of each server between the database stop and its upgrade, on an orchestrator that drives the hosts")
	flags.StringVar(&conf.ProvDbHostUpgradeScript, "prov-db-host-upgrade-script", "", "Local script run over ssh in the guest before its reboot in the rolling upgrade host step (kernel and packages); empty: reboot only")
	flags.IntVar(&conf.ProvDbHostRebootTimeout, "prov-db-host-reboot-timeout", 600, "Seconds for a host action (shutdown, start, reboot) and for the rebooted VM to run and answer on ssh")

	flags.BoolVar(&conf.Cloud18, "cloud18", false, "Enable Cloud 18 DBAAS")
	flags.StringVar(&conf.Cloud18Domain, "cloud18-domain", "", "DNS sub domain per organisation")
	flags.StringVar(&conf.Cloud18SubDomain, "cloud18-sub-domain", "", "DNS sub domain per replication-manger instance")
	flags.StringVar(&conf.Cloud18SubDomainZone, "cloud18-sub-domain-zone", "", "DNS sub domain geo zone per replication-manger instance")
	flags.BoolVar(&conf.Cloud18Shared, "cloud18-shared", false, "Enable cluster sharing for Cloud 18 DBAAS")
	flags.StringVar(&conf.Cloud18GitUser, "cloud18-gitlab-user", "", "Cloud 18 GitLab user")
	flags.StringVar(&conf.Cloud18GitPassword, "cloud18-gitlab-password", "", "Cloud 18 GitLab password")
	flags.StringVar(&conf.Cloud18IdentityURL, "cloud18-identity-url", config.ConstCloud18IdentityURL, "Cloud18 identity realm (OpenID Connect issuer): a person connects this replication-manager to it once (device login), for the S3 SSO storages, the Cloud18 vault and the Cloud18 GitLab token")
	flags.BoolVar(&conf.Cloud18SSOLogin, "cloud18-sso-login", false, "On a registered repman with a public https address (api-public-url) whose callback (<api-public-url>/api/auth/cloud18/callback) the Cloud18 realm accepts, the login page offers Sign in and Sign up with Cloud18 and checks the realm session silently (#2185). Off by default: no repman is declared in the realm unless it registers its own address; the Sign in form checks Cloud18 server-side without it")
	flags.BoolVar(&conf.Cloud18AutoReregister, "cloud18-auto-reregister", true, "When GitLab refuses the git token of an instance registered on Cloud18, it registers again by itself through the Cloud18 realm with the user and password kept by Register (encrypted with the instance key), under the same URI: the Register button's path, never GitLab's password grant. One attempt at a time, at most every 5 minutes while the realm or GitLab does not answer, none for 24 hours after Cloud18 refused the password. Off: a person registers again (GWARN022)")
	flags.BoolVar(&conf.Cloud18LoginResume, "cloud18-login-resume", true, "Keep the Cloud18 (OIDC) logins across a restart: the live logins are kept encrypted in the data directory (cloud18-logins.json, never pushed to git) and a session the restart left unverifiable is given again when the realm still accepts its login (#2341). Off: every restart signs the Cloud18 users out, the file is removed")
	flags.StringVar(&conf.Cloud18LoginACR, "cloud18-login-acr", "", "Authentication levels (OpenID Connect acr values, comma-separated) a Cloud18 login must reach on this repman, e.g. mfa for the password and a one-time code: repman asks the realm for them and refuses a realm token whose acr claim is not literally one of them (Sign in with Cloud18, the Sign in form, a bearer at the API or the MCP, a peer). Set for the Cloud18 Keycloak realm (acr as a string). Empty: any level")
	flags.StringVar(&conf.Cloud18LoginIdp, "cloud18-login-idp", "", "Where Sign in with Cloud18 is offered (cloud18-sso-login), the alias of the partner's identity provider in the Cloud18 realm: the login page adds a button (cloud18-login-idp-label) that sends the browser straight to that provider (kc_idp_hint), so a customer signs in with the account they already have there and the realm creates the Cloud18 account at the first login. Letters, digits, dot, underscore and hyphen. Empty: no such button")
	flags.StringVar(&conf.Cloud18LoginIdpLabel, "cloud18-login-idp-label", "", "The text of the button of cloud18-login-idp on the login page, e.g. Sign up with <partner> (64 characters at most). Empty: Sign in with your organization account")
	flags.StringVar(&conf.Cloud18PlatformDescription, "cloud18-platform-description", "", "Marketing banner display on the cloud18 portal describing the infrastucture")
	flags.StringVar(&conf.Cloud18ArchiveOfferRequests, "cloud18-archive-offer-requests", "", "Archive offers of the Cloud18 marketplace whose access the cluster asks the back-office for (comma-separated offer names): it delivers the S3 provider or the archive")
	flags.StringVar(&conf.Cloud18InfraDataCenters, "cloud18-infra-data-centers", "", "Infrastucture datacenters name")
	flags.Float64Var(&conf.Cloud18InfraPublicBandwidth, "cloud18-infra-public-bandwidth", 0, "Infrastucture public bandwidth")
	flags.Float64Var(&conf.Cloud18PromotionPct, "cloud18-promotion-pct", 0, "Promotion in pourcentage")
	flags.Float64Var(&conf.Cloud18MonthlyInfraCost, "cloud18-monthly-infra-cost", 0, "Monthly infrastructure cost")
	flags.Float64Var(&conf.Cloud18MonthlyLicenseCost, "cloud18-monthly-license-cost", 0, "Monthly license cost")
	flags.Float64Var(&conf.Cloud18MonthlySysopsCost, "cloud18-monthly-sysops-cost", 0, "Monthly sysops cost")
	flags.Float64Var(&conf.Cloud18MonthlyDbopsCost, "cloud18-monthly-dbops-cost", 0, "Monthly dbops cost")
	flags.Float64Var(&conf.Cloud18MonthlyExternalDbopsCost, "cloud18-monthly-external-dbops-cost", 0, "Monthly external dbops cost")
	flags.Float64Var(&conf.Cloud18MonthlyExternalSysopsCost, "cloud18-monthly-external-sysops-cost", 0, "Monthly external sysops cost")
	flags.Float64Var(&conf.Cloud18SlaResponseTime, "cloud18-sla-response-time", 0, "Time to response in hours")
	flags.Float64Var(&conf.Cloud18SlaRepairTime, "cloud18-sla-repair-time", 0, "Time to repair in hours")
	flags.Float64Var(&conf.Cloud18SlaProvisionTime, "cloud18-sla-provision-time", 0, "Time to provision in hours")
	flags.StringVar(&conf.Cloud18InfraGeoLocalizations, "cloud18-infra-geo-localizations", "", "Infrastucture geo zone")
	flags.StringVar(&conf.Cloud18InfraCPUModel, "cloud18-infra-cpu-model", "", "Infrastructure CPU model")
	flags.StringVar(&conf.Cloud18InfraCPUFreq, "cloud18-infra-cpu-freq", "", "Infrastructure CPU model")
	flags.StringVar(&conf.Cloud18DatabaseReadWriteSplitSrvRecord, "cloud18-database-read-write-split-srv-record", "", "Database reead write split SRV record host:port")
	flags.StringVar(&conf.Cloud18DatabaseReadSrvRecord, "cloud18-database-read-srv-record", "", "Database read SRV record host:port")
	flags.StringVar(&conf.Cloud18DatabaseReadWriteSrvRecord, "cloud18-database-read-write-srv-record", "", "Database read write  SRV record host:port")
	flags.StringVar(&conf.Cloud18DbaUserCredentials, "cloud18-dba-user-credentials", "", "Database credential")
	flags.StringVar(&conf.Cloud18SponsorUserCredentials, "cloud18-sponsor-user-credentials", "", "Sponsor db credential")
	flags.StringVar(&conf.Cloud18CostCurrency, "cloud18-cost-currency", "", "Cost currency")
	flags.StringVar(&conf.Cloud18DbOps, "cloud18-dbops", "", "Email for infrastucure dba")
	flags.StringVar(&conf.Cloud18ExternalDbOps, "cloud18-external-dbops", "", "Email for external partner dba")
	flags.StringVar(&conf.Cloud18ExternalDbOpsStatus, "cloud18-external-dbops-status", "", "Status for external dbops subscription, default empty. Valid values: [pending|active|expired]")
	flags.StringVar(&conf.Cloud18ExternalSysOps, "cloud18-external-sysops", "", "Email for external partner sysadmin")
	flags.StringVar(&conf.Cloud18ExternalSysOpsStatus, "cloud18-external-sysops-status", "", "Status for external sysadmin subscription, default empty. Valid values: [pending|active|expired]")
	flags.StringVar(&conf.Cloud18InfraCertifications, "cloud18-infra-certifications", "", "The type of auditing certificats made on the infrastructure")
	flags.StringVar(&conf.Cloud18SalesSubscriptionScript, "cloud18-sales-subscription-script", "", "Script when user subscribe to the cloud18 service")
	flags.StringVar(&conf.Cloud18SalesSubscriptionValidateScript, "cloud18-sales-subscription-validate-script", "", "Script when admin validate the subscription")
	flags.StringVar(&conf.Cloud18SalesUnsubscribeScript, "cloud18-sales-unsubscribe-script", "", "Script when user unsubscribe to the cloud18 service")
	flags.StringVar(&conf.Cloud18SalesExternalOpsValidateScript, "cloud18-sales-external-ops-validate-script", "", "Script when admin validate external ops")
	flags.StringVar(&conf.Cloud18SalesExternalOpsStopScript, "cloud18-sales-external-ops-stop-script", "", "Script when partnership with external ops ended")
	flags.BoolVar(&conf.Cloud18Alert, "cloud18-alert", true, "Enable Cloud 18 alerting")
	flags.StringVar(&conf.Cloud18AlertSlackChannel, "cloud18-alert-slack-channel", "signal18_alert", "Alert channel for cloud18")
	flags.StringVar(&conf.Cloud18AlertSlackURL, "cloud18-alert-slack-url", "https://meet.signal18.io/hooks/1wuk8e5sttd89epqoaff3y9t6y", "Slack webhook URL for cloud18")
	flags.StringVar(&conf.Cloud18AlertSlackUser, "cloud18-alert-slack-user", "repman", "Slack user for cloud18")
	flags.IntVar(&conf.Cloud18HealthRefreshInterval, "cloud18-health-refresh-interval", 30, "Health refresh interval in seconds")
	flags.StringVar(&conf.Cloud18PeerHealthMode, "cloud18-peer-health-mode", "pulling", "Peer health polling scope. pulling (DEFAULT) and smart both serve the for-sale catalog from the BO-aggregated peer.json and live-poll ONLY clusters this instance has a relationship to — own fleet (registering user) + delegated + active-session users' clusters + sale workflows. An instance with no such relationship (a fresh/browsing client) opens no peer connections. peering is a legacy full-mesh that live-polls EVERY peer incl. the for-sale catalog (O(N^2); opt-in only, never for clients). partner plan auto-promotes pulling->smart.")
	flags.BoolVar(&conf.Cloud18DisablePeers, "cloud18-disable-peers", false, "Hide peer clusters from dashboard")
	flags.BoolVar(&conf.Cloud18DisableForSale, "cloud18-disable-for-sale", false, "Hide clusters for sale from the marketplace (a Developer, Support or Support and Services plan, or a licence)")
	flags.StringVar(&conf.Cloud18HiddenPartners, "cloud18-hidden-partners", "", "Partners whose clusters this instance does not show nor quote, by their cloud18-domain, comma-separated (a partner plan only; empty shows every partner)")
	flags.BoolVar(&conf.Cloud18HideNewPartners, "cloud18-hide-new-partners", false, "Add each partner that appears in the catalogue to cloud18-hidden-partners (a partner plan only)")
	flags.StringVar(&conf.Cloud18KnownPartners, "cloud18-known-partners", "", "Partners this instance has already seen in the catalogue, comma-separated: kept by replication-manager for cloud18-hide-new-partners")
	flags.StringVar(&conf.Cloud18MarketplacePricingMode, "cloud18-marketplace-pricing-mode", config.ConstMarketplacePricingModeCsvServicePlan, "Marketplace pricing model. csv-service-plan (DEFAULT) uses a per-cluster service plan downloaded as CSV. global-unit-pricing prices clusters globally from cloud18-marketplace-dbu-price and cloud18-marketplace-apu-price (both in Eur), with no per-cluster plan.")
	flags.Float64Var(&conf.Cloud18MarketplaceDBUPrice, "cloud18-marketplace-dbu-price", 0, "Price per Database Unit in Eur, used when cloud18-marketplace-pricing-mode is global-unit-pricing")
	flags.Float64Var(&conf.Cloud18MarketplaceAPUPrice, "cloud18-marketplace-apu-price", 0, "Price per APU (Application Unit: 1 core, 2 GB RAM, 10 GB disk, no IOPS) in Eur, used when cloud18-marketplace-pricing-mode is global-unit-pricing")
	flags.Float64Var(&conf.Cloud18MarketplaceBKUPrice, "cloud18-marketplace-bku-price", 0, "Price per BKU and per month in Eur (1 BKU = 20 GB of local backup storage: the last backup of each server plus a local restic archive); 0 = not priced")
	flags.Float64Var(&conf.Cloud18MarketplaceBAUPrice, "cloud18-marketplace-bau-price", 0, "Price per BAU and per month in Eur (1 BAU = 20 GB of remote backup archive held by restic on S3/SFTP, no plan, billed on usage); applies to Signal18 or partner storage only; 0 = not priced")
	flags.IntVar(&conf.Cloud18MarketplaceOvercommitPricePct, "cloud18-marketplace-overcommit-price-pct", 150, "SURCHARGE on a unit consumed ABOVE the plan, in percent of the unit price (150 = the unit costs 2.5 times the price); asymmetric with cloud18-marketplace-undercommit-price-pct; applies to every unit family with a plan (DBU, APU, BKU), never to the BAU (pure usage)")
	flags.IntVar(&conf.Cloud18MarketplaceUndercommitPricePct, "cloud18-marketplace-undercommit-price-pct", 80, "REDUCTION on a plan unit left UNCONSUMED, in percent of the unit price (80 = the unit costs 0.2 times the price; 0 = the plan is billed in full); the pendant of cloud18-marketplace-overcommit-price-pct")
	flags.StringVar(&conf.Cloud18GatewayBandwidthMbit, "cloud18-gateway-bandwidth-mbit", "1000", "Uplink capacity of each Cloud18 gateway in Mb/s, comma-separated and aligned with cloud18-gateway-service (one value applies to all); the traffic of every cluster is tracked in Mb/s against it, not invoiced")
	flags.Float64Var(&conf.Cloud18MarketplaceGWUPrice, "cloud18-marketplace-gwu-price", 0, "Price per GWU and per month of gateway bandwidth held above the free allowance, in Eur (1 GWU = cloud18-marketplace-gwu-unit-mbit Mb/s in + out through the Cloud18 gateways, integrated over the month; the free units cost nothing). 0 = reported to the back office without an amount")
	flags.IntVar(&conf.Cloud18MarketplaceGWUFreeUnits, "cloud18-marketplace-gwu-free-units", 10, "GWU of gateway bandwidth free for every cluster (10 = 1 Gb/s at the default 100 Mb/s unit); bandwidth held above it is reported to the back office as borrowed, never blocked; per cluster override allowed")
	flags.Float64Var(&conf.Cloud18MarketplaceGWUUnitMbit, "cloud18-marketplace-gwu-unit-mbit", 100, "Size of one GWU in Mb/s (a 1000 Mb/s gateway = 10 GWU)")
	flags.BoolVar(&conf.Cloud18MarketplaceBAUClientStorage, "cloud18-marketplace-bau-client-storage", false, "The cluster's remote backup repository (S3/SFTP) is the client's own storage: its BAU are tracked but never priced")
	flags.BoolVar(&conf.Cloud18SelfServiceClusters, "cloud18-self-service-clusters", false, "Let registered Cloud18 users reaching this instance through peering create clusters here without subscription acceptance; the partner is only informed (OpenSVC and Kubernetes orchestrators)")
	flags.IntVar(&conf.Cloud18SelfServiceMaxClustersPerUser, "cloud18-self-service-max-clusters-per-user", 3, "Clusters a Cloud18 user may sponsor on this instance through self-service")
	flags.IntVar(&conf.Cloud18SelfServiceCacheSeconds, "cloud18-self-service-cache-seconds", 10, "Seconds the self-service status (pool, templates, enabled-script verdict) is served from a snapshot: one computation per interval whatever the request rate on /api/cloud18/self-service; 0 computes at every request")
	flags.StringVar(&conf.Cloud18SelfServiceClustersEnabledScript, "cloud18-self-service-clusters-enabled-script", "", "Script run before a self-service cluster creation (argv: identity, orchestrator; env REPMAN_IDENTITY, REPMAN_SPONSORED_CLUSTERS, REPMAN_NEEDED_DBU/APU, REPMAN_FREE_DBU/APU, REPMAN_BORROW_DBU/APU); a non-zero exit vetoes it, its first output line is the reason")
	flags.BoolVar(&conf.Cloud18SelfServiceClustersCanBorrow, "cloud18-self-service-clusters-can-borrow", false, "Let a self-service cluster be created on borrowed capacity (the over-commit pot) when the plan pot cannot guarantee its default units")
	flags.BoolVar(&conf.Cloud18SelfServiceClustersCanConsumeForSale, "cloud18-self-service-clusters-can-consume-for-sale", true, "Count the plans the clusters for sale (cloud18-shared) hold above their floors as room: in the self-service creation check, the Cloud18 quote, and the physical ledger's plan gate (plan increase, app add, create-child/staging) and borrow gate; off, only the free pots count")
	flags.StringVar(&conf.Cloud18GatewayDomainName, "cloud18-gateway-domain-name", "", "Cloud18 gateway VIP domain(s), comma-separated and aligned with cloud18-gateway-service; the first one is where the app CNAMEs point (the DNS round-robins the VIPs)")
	flags.StringVar(&conf.Cloud18SubscriptionPlan, "cloud18-subscription-plan", "free", "Cloud18 subscription plan code (validated by CRM)")
	flags.StringVar(&conf.Cloud18LicenseFile, "cloud18-license-file", "", "Path to a signed offline license (license.json; detached signature license.sig alongside). When set, the instance sources its Cloud18 plan from this file instead of the CRM — for air-gapped/PCI instances. Verified with plugin-signing-public-key. Empty = normal online CRM path")
	flags.StringVar(&conf.Cloud18CrmApiUrl, "cloud18-crm-api-url", "https://api.crm.ovh-fr-2.signal18.cloud18.io", "Cloud18 CRM API base URL used for cluster registration")
	flags.StringVar(&conf.Cloud18DomainAddScript, "cloud18-domain-add-script", "/usr/share/replication-manager/scripts/prov_domain_add_script.sh", "Script to add DNS CNAME entry to cloud18-gateway-domain-name")
	flags.StringVar(&conf.Cloud18DomainDropScript, "cloud18-domain-drop-script", "", "Script to drop DNS CNAME entry to cloud18-gateway-domain-name")
	flags.StringVar(&conf.Cloud18DomainUser, "cloud18-domain-user", "", "First parameter to pass prov-domain-?-script")
	flags.StringVar(&conf.Cloud18DomainSecret, "cloud18-domain-secret", "", "Second parameter to pass prov-domain-?-script")
	flags.IntVar(&conf.TemplateVariableMaxDepth, "template-var-max-depth", 10, "Maximum depth of template variable expansion")
	flags.BoolVar(&conf.TemplateStrict, "template-strict", false, "Enable strict template variable resolution")

	// Disable measurement in non provisioning version
	if WithProvisioning == "ON" {
		flags.BoolVar(&conf.Measurement, "measurement", true, "Enable measurement")
	} else {
		flags.BoolVar(&conf.Measurement, "measurement", false, "Enable measurement")
	}

	// The provisioning keys: their defaults with the provisioning profiles (tst, pro), their
	// zero value with osc, registered either way (one build, #2444).
	addFlagsWithDefaults(flags, WithProvisioning == "ON", func(flags *pflag.FlagSet) {
		flags.StringVar(&conf.Cloud18GatewayService, "cloud18-gateway-service", "", "Cloud18 OpenSVC HAProxy gateway service(s) namespace/svc/name, comma-separated: route fragments are published on every one of them")
		flags.StringVar(&conf.ProvDatadirVersion, "prov-db-datadir-version", "10.2", "Empty datadir to deploy for localtest")
		flags.StringVar(&conf.ProvDiskSystemSize, "prov-db-disk-system-size", "2", "Disk in g for micro service VM")
		flags.StringVar(&conf.ProvDiskTempSize, "prov-db-disk-temp-size", "128", "Disk in m for micro service VM")
		flags.StringVar(&conf.ProvDiskDockerSize, "prov-db-disk-docker-size", "2", "Disk in g for Docker Private per micro service VM")
		flags.StringVar(&conf.ProvDbImgResolved, "prov-db-docker-img-resolved", "", "Written by replication-manager: the release prov-db-docker-img resolved to at the last provision or rolling upgrade, as \"declared=explicit\" (mariadb:latest=mariadb:13.0.2); the service definition always carries the explicit release, so only an upgrade moves it (#1862)")
		flags.StringVar(&conf.ProvDbImg, "prov-db-docker-img", "mariadb:latest", "Docker image for database")
		flags.StringVar(&conf.ProvDbDockerXtrabackupImg, "prov-db-docker-xtrabackup-img", "", "Advanced setting. Official xtrabackup image (for example percona/percona-xtrabackup:8.4, or auto to derive it from the database image) whose xtrabackup, xbstream and socat are injected into the database jobs container; for the official MySQL (mysql) and Percona Server (percona/percona-server) images only, which do not ship them (OpenSVC, Kubernetes), ignored for any other image; the tag must match the server major version; empty = off, the database image must ship them")
		flags.BoolVar(&conf.ProvDbDockerEnginesBundle, "prov-db-docker-engines-bundle", true, "Official MariaDB images: the engines the db tags s3 and duckdb load (ha_s3.so, ha_duckdb.so) are fetched once per server release from MariaDB's own packages (mariadb-plugin-s3, mariadb-plugin-duckdb, with the libraries the image lacks) by an init container of the database's own image into the service volume, and the server's plugin directory points there (OpenSVC, Kubernetes); off = the image must ship them")
		flags.BoolVar(&conf.ProvDbColumnstoreThreads, "prov-db-columnstore-threads", false, "ColumnStore's threads sized from prov-db-cpu-cores (DBBC NumThreads, RowAggregation RowAggrThreads and RowAggrBuckets in Columnstore.xml, set by the ColumnStore entrypoint at each start): ColumnStore sizes them from the cores it sees, the host's in a container; off = ColumnStore's own defaults")
		flags.BoolVar(&conf.ProvDbColumnstoreDiskAggregation, "prov-db-columnstore-disk-aggregation", false, "ColumnStore aggregations beyond its join and aggregation memory go on in temporary files on the ColumnStore volume (RowAggregation AllowDiskBasedAggregation, SystemTempFileDir) instead of failing; off by default: a large GROUP BY that spills can return wrong totals with no error")
		flags.BoolVar(&conf.ProvDbColumnstoreDiskJoin, "prov-db-columnstore-disk-join", true, "ColumnStore joins whose small side exceeds its join and aggregation memory go on in temporary files on the ColumnStore volume (HashJoin AllowDiskBasedJoin, SystemTempFileDir) instead of failing (MCS-2001)")
		flags.IntVar(&conf.ProvDbColumnstoreBlockCacheMb, "prov-db-columnstore-block-cache-mb", 0, "ColumnStore block cache in MB (DBBC NumBlocksPct in Columnstore.xml), 0: a third of the columnstore share of prov-db-memory-shared-pct")
		flags.IntVar(&conf.ProvDbColumnstoreUmMemMb, "prov-db-columnstore-um-mem-mb", 0, "ColumnStore join and aggregation memory in MB (HashJoin TotalUmMemory in Columnstore.xml and columnstore_um_mem_limit), 0: two thirds of the columnstore share of prov-db-memory-shared-pct")
		flags.StringVar(&conf.ProvDBDockerTmpfsSize, "prov-db-docker-tmpfs-size", "256", "Docker tmpfs size in megabytes. If 0 or not set, no tmpfs will be used. Please note that tmpfs is a memory filesystem and will use memory from the host.")
		flags.StringVar(&conf.ProvDBDockerRunArgs, "prov-db-docker-run-args", "--ulimit nofile=262144:262144 --sysctl net.ipv4.tcp_tw_reuse=1 --sysctl net.core.somaxconn=1024  --sysctl net.ipv4.tcp_fin_timeout=10", "Additional docker run arguments for db")
		flags.BoolVar(&conf.ProvDBDockerRunArgsLimit, "prov-db-docker-run-args-limit", true, "Limit Cores and Memory according to configurator")
		flags.StringVar(&conf.ProvDBDockerJemallocPreload, "prov-db-docker-jemalloc-preload", "libjemalloc.so.2", "Library soname or path LD_PRELOADed in the database container for allocator tuning, with MALLOC_ARENA_MAX derived from prov-cores as the glibc fallback when the image lacks it; empty disables both exports")
		flags.StringVar(&conf.ProvDBJobsDockerRunArgs, "prov-db-jobs-docker-run-args", "--ulimit nofile=262144:262144", "Additional docker run arguments for db jobs")
		flags.StringVar(&conf.ProvProxDockerRunArgs, "prov-proxy-docker-run-args", "--ulimit nofile=262144:262144 --sysctl net.ipv4.tcp_tw_reuse=1 --sysctl net.core.somaxconn=1024  --sysctl net.ipv4.tcp_fin_timeout=10", "Additional docker run arguments for proxy")
		flags.StringVar(&conf.ProvType, "prov-db-service-type ", "package", "[package|docker|podman|oci|kvm|zone|lxc]")
		flags.StringVar(&conf.ProvAgents, "prov-db-agents", "", "Comma seperated list of agents for micro services provisionning")
		flags.StringVar(&conf.ProvDiskFS, "prov-db-disk-fs", "ext4", "[zfs|xfs|ext4]")
		flags.StringVar(&conf.ProvDiskFSCompress, "prov-db-disk-fs-compress", "off", " ZFS supported compression [off|gzip|lz4]")
		flags.StringVar(&conf.ProvDiskPool, "prov-db-disk-pool", "none", "[none|zpool|lvm]")
		flags.StringVar(&conf.ProvDiskType, "prov-db-disk-type", "loopback", "[loopback|physical|pool|directory|volume]")
		flags.StringVar(&conf.ProvVolumeDocker, "prov-db-volume-docker", "", "Volume name in case of docker private")
		flags.StringVar(&conf.ProvVolumeData, "prov-db-volume-data", "default", "Volume name for the datadir")
		flags.StringVar(&conf.ProvVolumeDataFailover, "prov-db-volume-data-failover", "drbd", "Active-passive topology: failover-capable pool of the single server's data volume; the service is placed on the server's agents and moves with its data. Empty = pinned to one node on prov-db-volume-data")
		flags.StringVar(&conf.ProvDBRunAsUID, "prov-db-run-as-uid", "", "Advanced setting. Numeric UID[:GID] the provisioned database container runs as (OpenSVC --user, Kubernetes securityContext); GID defaults to UID, 0 = root; empty = legacy behavior (--user mysql for MySQL images, the image's own user otherwise)")
		flags.StringVar(&conf.ProvDBVolumeUID, "prov-db-volume-uid", "", "Advanced setting. Numeric UID[:GID] that owns the provisioned database data volume (OpenSVC volume owner and bootstrap chown, Kubernetes init chown); GID defaults to UID, 0 = root; empty = legacy behavior (999:999, none on Kubernetes), except Percona Server images which use 1001")
		flags.StringVar(&conf.ProvDiskDevice, "prov-db-disk-device", "", "loopback:path-to-loopfile|physical:/dev/xx|pool:pool-name|directory:/srv")
		flags.BoolVar(&conf.ProvDiskSnapshot, "prov-db-disk-snapshot-prefered-master", false, "Take snapshoot of prefered master")
		flags.IntVar(&conf.ProvDiskSnapshotKeep, "prov-db-disk-snapshot-keep", 7, "Keek this number of snapshoot of prefered master")
		flags.StringVar(&conf.ProvNetIface, "prov-db-net-iface", "eth0", "HBA Device to hold Ips")
		flags.StringVar(&conf.ProvGateway, "prov-db-net-gateway", "192.168.0.254", "Micro Service network gateway")
		flags.StringVar(&conf.ProvNetmask, "prov-db-net-mask", "255.255.255.0", "Micro Service network mask")
		flags.BoolVar(&conf.ProvUseIpv6, "prov-use-ipv6", false, "Use IPv6 addresses for provisioned services")
		flags.StringVar(&conf.ProvDBLoadCSV, "prov-db-load-csv", "", "List of shema.table csv file to load a bootstrap")
		flags.StringVar(&conf.ProvDBLoadSQL, "prov-db-load-sql", "", "List of sql scripts file to load a bootstrap")
		flags.StringVar(&conf.ProvProxType, "prov-proxy-service-type", "package", "[package|docker|podman|oci|kvm|zone|lxc]")
		flags.StringVar(&conf.ProvProxAgents, "prov-proxy-agents", "", "Comma seperated list of agents for micro services provisionning")
		flags.StringVar(&conf.ProvProxAgentsFailover, "prov-proxy-agents-failover", "", "Service Failover Agents")
		flags.StringVar(&conf.ProvProxDiskFS, "prov-proxy-disk-fs", "ext4", "[zfs|xfs|ext4]")
		flags.StringVar(&conf.ProvProxDiskPool, "prov-proxy-disk-pool", "none", "[none|zpool|lvm]")
		flags.StringVar(&conf.ProvProxDiskType, "prov-proxy-disk-type", "loopback", "[loopback|physical|pool|directory|volume]")
		flags.StringVar(&conf.ProvProxDiskDevice, "prov-proxy-disk-device", "", "[path-to-loopfile|/dev/xx]")
		flags.StringVar(&conf.ProvProxVolumeData, "prov-proxy-volume-data", "default", "Volume name of the data files")
		flags.StringVar(&conf.ProvProxNetIface, "prov-proxy-net-iface", "eth0", "HBA Device to hold Ips")
		flags.StringVar(&conf.ProvProxGateway, "prov-proxy-net-gateway", "192.168.0.254", "Micro Service network gateway")
		flags.StringVar(&conf.ProvProxNetmask, "prov-proxy-net-mask", "255.255.255.0", "Micro Service network mask")
		flags.StringVar(&conf.ProvProxRouteAddr, "prov-proxy-route-addr", "", "Route adress to databases proxies")
		flags.StringVar(&conf.ProvProxRoutePort, "prov-proxy-route-port", "", "Route Port to databases proxies")
		flags.StringVar(&conf.ProvProxRouteMask, "prov-proxy-route-mask", "255.255.255.0", "Route Netmask to databases proxies")
		flags.StringVar(&conf.ProvProxRoutePolicy, "prov-proxy-route-policy", "failover", "Route policy failover or balance")
		flags.StringVar(&conf.ProvProxProxysqlImg, "prov-proxy-docker-proxysql-img", "signal18/proxysql:1.4", "Docker image for proxysql")
		flags.StringVar(&conf.ProvProxMaxscaleImg, "prov-proxy-docker-maxscale-img", "mariadb/maxscale:2.4.10-1", "Docker image for maxscale proxy (2.4.10-1 is the oldest tag still published on Docker Hub -- 2.2/2.3 have been removed)")
		flags.StringVar(&conf.ProvProxHaproxyImg, "prov-proxy-docker-haproxy-img", "haproxytech/haproxy-alpine:2.4", "Docker image for haproxy")
		flags.StringVar(&conf.ProvProxMysqlRouterImg, "prov-proxy-docker-mysqlrouter-img", "pulsepointinc/mysql-router", "Docker image for MySQLRouter")
		flags.StringVar(&conf.ProvProxShardingImg, "prov-proxy-docker-shardproxy-img", "mariadb:13.0.2", "Docker image of the Spider sharding proxy: an official MariaDB image, whose Spider engine (mariadb-plugin-spider of its exact release) the engines bundle fetches (prov-db-docker-engines-bundle, proxy data on a volume); an image that ships Spider itself is used as it is")
		flags.StringVar(&conf.ProvSphinxImg, "prov-sphinx-docker-img", "leodido/sphinxsearch", "Docker image for SphinxSearch")
		flags.StringVar(&conf.ProvSphinxTags, "prov-sphinx-tags", "masterslave", "playbook configuration tags wsrep,multimaster,masterslave")
		flags.StringVar(&conf.ProvSphinxType, "prov-sphinx-service-type", "package", "[package|docker]")
		flags.StringVar(&conf.ProvSphinxAgents, "prov-sphinx-agents", "", "Comma seperated list of agents for micro services provisionning")
		flags.StringVar(&conf.ProvSphinxDiskFS, "prov-sphinx-disk-fs", "ext4", "[zfs|xfs|ext4]")
		flags.StringVar(&conf.ProvSphinxDiskPool, "prov-sphinx-disk-pool", "none", "[none|zpool|lvm]")
		flags.StringVar(&conf.ProvSphinxDiskType, "prov-sphinx-disk-type", "[loopback|physical]", "[none|zpool|lvm]")
		flags.StringVar(&conf.ProvSphinxDiskDevice, "prov-sphinx-disk-device", "[loopback|physical]", "[path-to-loopfile|/dev/xx]")
		flags.StringVar(&conf.ProvSphinxMem, "prov-sphinx-memory", "256M", "Sphinx container memory, value with unit e.g. 256M, 1G")
		flags.StringVar(&conf.ProvSphinxDisk, "prov-sphinx-disk-size", "20G", "Sphinx container disk size, value with unit e.g. 20G, 100G")
		flags.StringVar(&conf.ProvSphinxCores, "prov-sphinx-cpu-cores", "1", "Number of cpu cores for the micro service VM")
		flags.StringVar(&conf.ProvSphinxCron, "prov-sphinx-reindex-schedule", "@5", "task time to 5 minutes for index rotation")
		flags.StringVar(&conf.ProvSphinxIndexName, "prov-sphinx-index-name", "repman", "With the Manticore image: the name of the plain index its configuration declares (manticore.conf, written by replication-manager)")
		flags.StringVar(&conf.ProvSphinxIndexQuery, "prov-sphinx-index-query", "", "With the Manticore image: the sql_query of that index, run on the cluster's master by the indexer at start (its first column the document id); empty: no index declared")
		flags.StringVar(&conf.ProvSSLCa, "prov-tls-server-ca", "", "server TLS ca")
		flags.StringVar(&conf.ProvSSLCert, "prov-tls-server-cert", "", "server TLS cert")
		flags.StringVar(&conf.ProvSSLKey, "prov-tls-server-key", "", "server TLS key")
		flags.BoolVar(&conf.ProvNetCNI, "prov-net-cni", false, "Networking use CNI")
		flags.StringVar(&conf.ProvNetCNICluster, "prov-net-cni-cluster", "default", "Name of of the OpenSVC network")
		flags.BoolVar(&conf.ProvKubeImageForcePull, "prov-kube-image-force-pull", false, "Kubernetes only: force ImagePullPolicy=Always on the database container instead of the default IfNotPresent")
		flags.StringVar(&conf.ProvKubeStorageClass, "prov-kube-storage-class", "", "Kubernetes only: StorageClass for the database PVC (empty uses the cluster's default StorageClass). Only applies to a server's PVC that doesn't exist yet -- an existing PVC keeps its original StorageClass across reprovisions, since StorageClassName is immutable and the PVC is never auto-deleted")
		flags.StringVar(&conf.ProvKubeProxyStorageClass, "prov-kube-proxy-storage-class", "", "Kubernetes only: StorageClass for the proxy PVC (empty uses the cluster's default StorageClass). Only applies to a proxy's PVC that doesn't exist yet -- an existing PVC keeps its original StorageClass across reprovisions, since StorageClassName is immutable and the PVC is never auto-deleted")
		flags.StringVar(&conf.ProvKubePVCLayout, "prov-kube-pvc-layout", "service-dirs-v1", "Kubernetes only: layout of a database PVC that does not exist yet, service-dirs-v1 (OpenSVC's service directory: data, etc/mysql, init) or legacy (the datadir at the PVC root, conf.d only); an existing PVC keeps the layout its annotation says")
		flags.StringVar(&conf.ProvNetDockerRunArgs, "prov-net-docker-run-args", "--sysctl net.ipv4.tcp_tw_reuse=1 --sysctl net.core.somaxconn=1024  --sysctl net.ipv4.tcp_fin_timeout=10", "Additional docker run arguments for netns container")
		flags.BoolVar(&conf.ProvDockerDaemonPrivate, "prov-docker-daemon-private", true, "Use global or private registry per service")
		flags.StringVar(&conf.ProvDBCompliance, "prov-db-compliance", "", "Path of compliance file for DB configuration")
		flags.StringVar(&conf.ProvProxyCompliance, "prov-proxy-compliance", "", "Path of compliance file for Proxy configuration")
		flags.BoolVar(&conf.ProvAutoUpdateCompliance, "prov-auto-update-compliance", true, "Auto-update compliance best practices from back office or binary upgrades")
		flags.BoolVar(&conf.ProvDBComplianceAutoAgree, "prov-db-compliance-auto-agree", false, "Auto-agree value-differs config deltas to the compliance value on the DB (DB-side counterpart of prov-auto-update-compliance); off by default, value-changes only")
		flags.BoolVar(&conf.ProvDBCreateReplicationUser, "prov-db-create-replication-user", true, "At provisioning, create the replication user (replication-credential) on every database server, outside the binary log, when it is not the database user")
		flags.BoolVar(&conf.MeasurementAutoClampLimit, "measurement-auto-clamp-limit", false, "Auto clamp to allowed value for measurement if exceed the min-max boundaries")
		flags.BoolVar(&conf.ProvObjectAllowOverwrite, "prov-object-allow-overwrite", true, "Allow overwriting config/secret keys when objects already exist")

		// The OpenSVC keys: their defaults with the pro profile, their zero value otherwise.
		addFlagsWithDefaults(flags, WithOpenSVC == "ON", func(flags *pflag.FlagSet) {
			flags.BoolVar(&conf.Enterprise, "opensvc", true, "Provisioning via opensvc")
			flags.IntVar(&conf.ProvEventTimeout, "prov-timeout", 600, "Timeout in seconds for provisionning operations")
			flags.StringVar(&conf.ProvHost, "opensvc-host", "collector.signal18.io:443", "OpenSVC collector API")
			flags.StringVar(&conf.ProvAdminUser, "opensvc-admin-user", "root@signal18.io:opensvc", "OpenSVC collector admin user")
			flags.BoolVar(&conf.ProvRegister, "opensvc-register", false, "Register user codeapp to collector, load compliance")
			flags.StringVar(&conf.ProvOpensvcP12Certificate, "opensvc-p12-certificate", "/etc/replication-manager/s18.p12", "Certicate used for socket vs collector API opensvc-host refer to a cluster VIP")
			flags.BoolVar(&conf.ProvOpensvcUseCollectorAPI, "opensvc-use-collector-api", false, "Use the collector API instead of cluster VIP")
			flags.StringVar(&conf.KubeConfig, "kube-config", "", "path to ks8 config file")
			flags.StringVar(&conf.ProvOpensvcCollectorAccount, "opensvc-collector-account", "/etc/replication-manager/account.yaml", "Openscv collector account")
			flags.IntVar(&conf.ProvOpensvcV3ProvisionDelay, "opensvc-v3-provision-delay", 10, "Seconds to wait after template creation before provisioning in V3")
			flags.BoolVar(&conf.ProvOpensvcImageForcePull, "opensvc-image-force-pull", false, "Force docker image pull when generating the service template")
			flags.BoolVar(&conf.ProvOpensvcUseOrchestratedStart, "opensvc-use-orchestrated-start", false, "Use orchestrated abort+restart instead of instance-level start for HA-safe recovery from warn state")

			if conf.ProvOpensvcUseCollectorAPI {
				dbConfig := viper.New()
				dbConfig.SetConfigType("yaml")
				file, err := os.ReadFile(conf.ProvOpensvcCollectorAccount)
				if err != nil {
					repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Provide OpenSVC account file : %s", err)
				}

				dbConfig.ReadConfig(bytes.NewBuffer(file))
				conf.ProvUser = dbConfig.Get("email").(string) + ":" + dbConfig.Get("hashed_password").(string)
				crcTable := crc64.MakeTable(crc64.ECMA)
				conf.ProvCodeApp = "ns" + strconv.FormatUint(crc64.Checksum([]byte(dbConfig.Get("email").(string)), crcTable), 10)
			}
		})
	})

	flags.StringVar(&conf.ProvDockerRegistryCredentials, "prov-docker-registry-credentials", "", "Docker registry credentials for private registry. Format: url:port:user:password")

	flags.BoolVar(&conf.AppOn, "app-on", false, "Enable application mode")
	flags.IntVar(&conf.AppErrorDebounceThreshold, "app-error-debounce-threshold", 3, "Consecutive app route failures before emitting runtime app errors")
	flags.BoolVar(&conf.MonitorAppProduct, "monitor-app-product", true, "Monitor the apps whose app-monitor-mode names a product (redis, memcached...) with its product monitor plugin; off: they are probed on their port")
	flags.IntVar(&conf.AppRefreshConcurrency, "app-refresh-concurrency", 2, "Deprecated, ignored: each app is checked in its own goroutine (#2209)")
	flags.IntVar(&conf.LogAppLevel, "app-log-level", 3, "Log level for application")
	flags.StringVar(&conf.ProvAppAgents, "prov-app-agents", "", "App agents for micro services provisionning.")
	flags.StringVar(&conf.ProvAppDisk, "prov-app-disk-size", "4G", "Disk in g for micro service VM. When cloud18 credit system is used, this is the base for 1 credit")
	flags.StringVar(&conf.ProvAppCpuCores, "prov-app-cpu-cores", "1", "Cpu cores. When cloud18 credit system is used, this is the base for 1 credit")
	flags.StringVar(&conf.ProvAppStartTimeout, "prov-app-start-timeout", "2m", "Start and image pull timeout of an app container in the orchestrator service definition (om3 start_timeout and pull_timeout, e.g. 2m, 15m): the default of every app, a template or an app may set its own for a heavy image")
	flags.StringVar(&conf.ProvDbStartTimeout, "prov-db-start-timeout", "2m", "Start and image pull timeout of a database container (and its jobs sidecar, pause and sensor containers) in the orchestrator, a positive duration; the orchestrator's own defaults are 5s and 2m, too short for a container whose image was purged")
	flags.StringVar(&conf.ProvProxyStartTimeout, "prov-proxy-start-timeout", "2m", "Start and image pull timeout of a proxy container (and its pause and sensor containers) in the orchestrator, a positive duration; the orchestrator's own defaults are 5s and 2m, too short for a container whose image was purged")
	flags.StringVar(&conf.ProvAppMem, "prov-app-memory", "1G", "App container memory, value with unit e.g. 256M, 1G. Base for 1 credit in cloud18")
	flags.StringVar(&conf.ProvAppHATopology, "prov-app-ha-topology", "failover", "High availability mode for application. [failover|flex]")
	flags.StringVar(&conf.ProvAppSizingMode, "prov-app-sizing-mode", "", "Cluster-level app sizing policy: 'unit' (App Unit credit-based) or 'manual' (direct resource edit). Empty means legacy mode.")
	flags.StringVar(&conf.ProvAppTemplateRepo, "prov-app-template-repo", "https://github.com/signal18/cloud18-templates", "Git repository for application templates (cluster-scoped)")
	flags.StringVar(&conf.ProvAppTemplateRepoBranch, "prov-app-template-repo-branch", config.DefaultAppTemplateRepoBranch, "Git repository branch for application templates (cluster-scoped)")
	flags.StringVar(&conf.ProvAppTemplateRepoUser, "prov-app-template-repo-user", "", "Git repository user for application templates (cluster-scoped)")
	flags.StringVar(&conf.ProvAppTemplateRepoPassword, "prov-app-template-repo-password", "", "Git repository password for application templates (cluster-scoped)")
	flags.IntVar(&conf.ProvAppTemplateRepoTimeout, "prov-app-template-repo-timeout", 30, "Git repository timeout for application templates (cluster-scoped)")
	flags.BoolVar(&conf.ProvAppTemplateRepoAllowOverride, "prov-app-template-repo-allow-override", true, "Allow clusters to override inherited prov-app-template-repo* defaults")
	flags.StringVar(&conf.ProvAppDockerRuntime, "prov-app-docker-runtime", config.ConstAppDockerRuntimeAuto, "Docker runtime of the containers that run a client app image (the app, its jobs sidecar, its reload task): auto (runsc-hostnet, the gVisor sandbox, on a Cloud18 instance; none otherwise), none or empty (the node's default runtime), or the name of a runtime registered in the docker daemon of every node that runs apps. Global, admin only")
	flags.IntVar(&conf.ProvAppDockerNofile, "prov-app-docker-nofile", 262144, "Open files (soft and hard limit, docker --ulimit nofile) of the containers of a database or storage app (app-stateful: ClickHouse, Manticore, Elasticsearch, RustFS...) under the node's runtime; 0: the node's (often a soft limit of 1024: Manticore stopped accepting connections). Global, admin only")
	flags.StringVar(&conf.ProvAppDockerTrusted, "prov-app-docker-trusted", "", "Comma-separated list of app ids (ap<n>, as the API names an app) whose containers run under the node's default runtime instead of prov-app-docker-runtime: an app of the instance's own, trusted by its admin. Each one opens WARN0329 while the sandbox is on. Global, admin only")
	flags.BoolVar(&conf.ProvAppIPv6Forward, "prov-app-ipv6-forward", true, "Add the IPv6 forward sidecar to the apps that set app-ipv6-forward-ports (an image listening on IPv4 only, on an IPv6-only network); off: no app of the cluster gets it. Applied at the app's next reprovision")
	flags.BoolVar(&conf.TerminalSessionResume, "terminal-session-resume", false, "Enable terminal session resume")
	flags.StringVar(&conf.TerminalSessionManager, "terminal-session-manager", "tmux", "Terminal session manager: tmux|screen")
	flags.BoolVar(&conf.TerminalSessionEnabled, "terminal-session-enabled", false, "Enable terminal session")
	flags.StringVar(&conf.TerminalSessionAuth, "terminal-session-auth", config.ConstTerminalAuthLocal, "Logins allowed to open a terminal (comma-separated): local (an account of this repman), cloud18-mfa (a Cloud18 login, only while cloud18-login-acr asks a second factor). A Cloud18 login without it and an API token are refused. Empty: local")
}

// DicoverClusters from viper merged config send a sperated list of clusters
func (repman *ReplicationManager) DiscoverClusters(FirstRead *viper.Viper) string {
	m := FirstRead.AllKeys()

	var clusterDiscovery = map[string]string{}
	var discoveries []string
	for _, k := range m {

		if strings.Contains(k, ".") {
			mycluster := strings.Split(k, ".")[0]
			// the orchestrator blocks' table is never a cluster (ORCHESTRATOR_INTERFACE.md 3.1)
			defaults := []string{"default", "saved-default", "overwrite-default", config.OrchestratorConfigTable}
			lowername := strings.ToLower(mycluster)
			if !slices.Contains(defaults, lowername) {
				mycluster = strings.TrimPrefix(mycluster, "saved-")
				_, ok := clusterDiscovery[mycluster]
				if !ok {
					clusterDiscovery[mycluster] = mycluster
					discoveries = append(discoveries, mycluster)
					repman.Logrus.Infof("Cluster discover from config: %s", strings.Split(k, ".")[0])
				}
			}

		}
	}

	for _, mycluster := range repman.discoverClustersFromEnv() {
		_, ok := clusterDiscovery[mycluster]
		if !ok {
			clusterDiscovery[mycluster] = mycluster
			discoveries = append(discoveries, mycluster)
		}
	}
	return strings.Join(discoveries, ",")

}

func (repman *ReplicationManager) OverwriteParameterFlags(destViper *viper.Viper) {
	m := viper.AllSettings()
	//m := viper.AllSettings()
	for k, v := range m {
		if destViper.Get(k) != viper.Get(k) {
			fmt.Printf("%s:%v\n", k, v)
		}

	}

}

func shouldParseFlags() bool {
	return !strings.HasSuffix(os.Args[0], ".test")
}

func (repman *ReplicationManager) hasExplicitWorkingDir(defaultViper *viper.Viper) bool {
	if defaultViper != nil && defaultViper.IsSet("monitoring-datadir") {
		return true
	}
	envDefault := envViperForScope("DEFAULT")
	if envDefault.IsSet("monitoring-datadir") {
		return true
	}
	return slices.Contains(repman.CommandLineFlag, "monitoring-datadir")
}

func (repman *ReplicationManager) discoverClustersFromEnv() []string {
	keys := repman.defaultConfigKeys()
	if len(keys) == 0 {
		return nil
	}

	suffixes := make([]string, 0, len(keys))
	for _, key := range keys {
		normalized := strings.ToUpper(strings.ReplaceAll(key, "-", "_"))
		normalized = strings.ReplaceAll(normalized, ".", "_")
		suffixes = append(suffixes, "_"+normalized)
	}

	prefix := config.EnvPrefix + "_"
	clusters := make([]string, 0)
	seen := make(map[string]struct{})
	for _, env := range os.Environ() {
		parts := strings.SplitN(env, "=", 2)
		name := parts[0]
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		if strings.HasPrefix(name, prefix+"DEFAULT_") || isInstallProfileEnv(name) {
			continue
		}
		for _, suffix := range suffixes {
			if strings.HasSuffix(name, suffix) {
				scope := strings.TrimSuffix(strings.TrimPrefix(name, prefix), suffix)
				if scope == "" {
					break
				}
				cluster := strings.ToLower(scope)
				if _, ok := seen[cluster]; !ok {
					seen[cluster] = struct{}{}
					clusters = append(clusters, cluster)
				}
				break
			}
		}
	}

	return clusters
}

func (repman *ReplicationManager) defaultConfigKeys() []string {
	keys := make([]string, 0, len(repman.DefaultFlagMap))
	for key := range repman.DefaultFlagMap {
		keys = append(keys, key)
	}
	return keys
}

func envViperForScope(scope string) *viper.Viper {
	envViper := viper.New()
	envViper.SetEnvKeyReplacer(strings.NewReplacer("-", "_", ".", "_"))
	envViper.SetEnvPrefix(config.EnvScopePrefix(scope))
	envViper.AutomaticEnv()
	return envViper
}

func (repman *ReplicationManager) applyViperOverrides(dest *config.Config, source *viper.Viper, keys []string) error {
	overrides := make(map[string]interface{})
	for _, key := range keys {
		if source.IsSet(key) {
			overrides[key] = source.Get(key)
		}
	}
	if len(overrides) == 0 {
		return nil
	}
	decoder, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
		TagName:          "mapstructure",
		WeaklyTypedInput: true,
		Result:           dest,
	})
	if err != nil {
		return err
	}
	return decoder.Decode(overrides)
}

func (repman *ReplicationManager) applyViperOverridesToMap(dest map[string]interface{}, source *viper.Viper, keys []string) {
	for _, key := range keys {
		if source.IsSet(key) {
			dest[key] = source.Get(key)
		}
	}
}

func (repman *ReplicationManager) initFS(conf config.Config) error {
	//test si y'a  un repertoire ./.replication-manager sinon on le créer
	//test si y'a  un repertoire ./.replication-manager/config.toml sinon on le créer depuis embed
	//test y'a  un repertoire ./.replication-manager/data sinon on le créer
	//test y'a  un repertoire ./.replication-manager/share sinon on le créer
	//repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Embeded run config dir : %s", conf.ConfDir)

	if conf.ConfDirBackup == "" && WithArbitration != "ON" {
		repman.Logrus.Fatalf("Monitoring config backup directory not defined")
	}

	if _, err := os.Stat(conf.ConfDirExtra); os.IsNotExist(err) {
		os.MkdirAll(conf.ConfDirExtra, os.ModePerm)
		os.MkdirAll(conf.ConfDirExtra+"/cluster.d", os.ModePerm)
		if WithArbitration != "ON" && conf.ConfDirBackup != "" {
			os.MkdirAll(conf.ConfDirBackup, os.ModePerm)
		}
	}

	if conf.WithEmbed == "ON" {
		if _, err := os.Stat(conf.BaseDir); os.IsNotExist(err) {
			os.MkdirAll(conf.BaseDir, os.ModePerm)
			os.MkdirAll(conf.BaseDir+"/data", os.ModePerm)
			os.MkdirAll(conf.BaseDir+"/share", os.ModePerm)
		}
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Embeded run config dir : %s", conf.ConfDir)

		if _, err := os.Stat(conf.ConfDir + "/config.toml"); os.IsNotExist(err) {

			file, err := etc.EmbededDbModuleFS.ReadFile("local/embed/config.toml")
			if err != nil {
				repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "failed opening file because: %s", err.Error())
				return err
			}
			err = os.WriteFile(conf.ConfDir+"/config.toml", file, 0644) //remplacer nil par l'obj créer pour config.toml dans etc/local/embed
			if err != nil {
				repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "failed write file because: %s", err.Error())
				return err
			}
			if _, err := os.Stat(conf.BaseDir + "/config.toml"); os.IsNotExist(err) {
				repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "failed create "+conf.ConfDirBackup+"config.toml file because: %s", err.Error())
				return err
			}
		}
	}

	return nil
}

func (repman *ReplicationManager) MergeOnStart(conf config.Config) error {
	repman.InitConfig(conf, false)

	if !repman.Conf.MonitoringMergeConfigOnStart {
		return fmt.Errorf(ConfigMergeInactive)
	}

	ImmFlagMap := repman.ImmuableFlagMaps["default"]
	configPath := repman.Conf.ConfigFile
	if configPath == "" {
		if conf.WithTarball == "ON" {
			configPath = "/usr/local/replication-manager/etc/config.toml"
		} else if conf.WithEmbed == "ON" {
			configPath = repman.Conf.ConfDirExtra + "/config.toml"
		} else {
			configPath = "/etc/replication-manager/config.toml"
		}
	}

	if err := repman.Conf.MergeConfig(repman.Conf.WorkingDir, "default", ImmFlagMap, repman.DefaultFlagMap, configPath); err != nil {
		return fmt.Errorf("Merge failed at default conf. Path: %s. Error: %v", configPath, err)
	}

	for _, clusterName := range repman.ClusterList {
		configPath = repman.Conf.ClusterConfigPath + "/" + clusterName + ".toml"
		ImmFlagMap = repman.ImmuableFlagMaps[clusterName]
		if err := repman.Conf.MergeConfig(repman.Conf.WorkingDir, clusterName, ImmFlagMap, repman.DefaultFlagMap, configPath); err != nil {
			return fmt.Errorf("Merge failed at cluster %s conf. Path: %s. Error: %v", clusterName, configPath, err)
		}
	}
	return nil
}

// monitoringSaveConfigEnabled resolves whether startup loads the datadir saved
// overlays (default.toml + <cluster>/<cluster>.toml, i.e. the [saved-*]
// sections). It must default to flagDefault (the monitoring-save-config pflag
// default, true) when the key is ABSENT from the config file.
//
// The bug this fixes: reading a bare firstRead.GetBool("default.monitoring-save-config")
// returns false when the key is not present in the file, so the datadir
// overlays were skipped at startup — even though the SAVE path is gated on
// conf.ConfRewrite (the same flag, default true) and had been writing them. A
// user who never sets monitoring-save-config in their config therefore had
// their per-cluster changes persisted to disk/git but silently reverted on
// every restart (e.g. custom backup-mysqldump-options). Aligning the load gate
// with the save gate removes the asymmetry.
func monitoringSaveConfigEnabled(firstRead *viper.Viper, flagDefault bool) bool {
	if firstRead.IsSet("default.monitoring-save-config") {
		return firstRead.GetBool("default.monitoring-save-config")
	}
	return flagDefault
}

func (repman *ReplicationManager) InitConfig(conf config.Config, init_git bool) {
	if repman.Conf == nil {
		repman.Conf = new(config.Config)
	}

	if repman.Logrus == nil {
		repman.Logrus = log.New()
	}
	if repman.ConfigManager == nil {
		repman.ConfigManager = manager.NewConfigManager(config.NewLogrusWrapper(repman.Conf, repman.Logrus))
		// a push GitLab refuses asks the tokens' one owner to renew them, or to register the
		// instance again through the Cloud18 realm (cloud18Reregister)
		repman.ConfigManager.OnCloud18GitTokenRefused = func(conf *config.Config) {
			if conf == repman.Conf {
				repman.rotateCloud18GitTokens(conf, true)
			}
		}
		// Stamp last-sync freshness from where the sync actually happens (the worker),
		// not from the dead repman.PushConfigToGit helper.
		repman.ConfigManager.SetSyncStampHook(func(op string, at time.Time) {
			if op == "push" {
				repman.LastConfigGitPush = at
			} else {
				repman.LastConfigGitPull = at
			}
		})
	}

	if repman.DeprecatedKeys == nil {
		repman.DeprecatedKeys = make(map[string]map[string]bool)
	}

	// Partner-plan instances run their own fleet and benefit from direct
	// cross-repman polling, so promote the "pulling" default to "smart" for them.
	// Every other plan stays on the BO-aggregated "pulling" default so hundreds of
	// registered clients never fan out (O(N^2) polling of shared clusters). An
	// explicit non-default mode is always respected.
	if repman.Conf.Cloud18PeerHealthMode == "pulling" && repman.Conf.Cloud18SubscriptionPlan == "partner" {
		repman.Conf.Cloud18PeerHealthMode = "smart"
	}
	repman.PeerManager = peer.NewPeerManager(repman.Conf.Cloud18HealthRefreshInterval)
	repman.PeerManager.SetHealthMode(repman.Conf.Cloud18PeerHealthMode)
	conf.ParseJobsExecOverrides()
	repman.ModTimes = make(map[string]time.Time)
	repman.ServerScopeList = make(map[string]bool)
	repman.VersionConfs = make(map[string]*config.ConfVersion)
	repman.ImmuableFlagMaps = make(map[string]map[string]interface{})
	repman.DynamicFlagMaps = make(map[string]map[string]interface{})
	repman.Partners = make([]config.Partner, 0)
	repman.OpenSVCStats.Store([]opensvc.DaemonNodeStats{})
	ImmuableMap := make(map[string]interface{})
	DynamicMap := make(map[string]interface{})
	repman.cloud18CheckSum = nil

	// call after init if configuration file is provide

	//if repman is embed, create folders and load missing embedded files
	repman.ServerScopeList = config.GetParamsByScope("server")

	if !repman.ReadOnlyCommand {
		repman.initFS(conf)
	}

	//init viper to read config file .toml
	firstRead := viper.GetViper()
	firstRead.SetConfigType("toml")
	firstRead.SetEnvKeyReplacer(strings.NewReplacer("-", "_", ".", "_"))
	firstRead.SetEnvPrefix(config.EnvScopePrefix("DEFAULT"))
	firstRead.AutomaticEnv()

	//DefaultFlagMap is a map that contain all default flag value, set in the server_monitor.go file
	//fmt.Printf("%s", repman.DefaultFlagMap)

	//if a config file is already define
	if conf.ConfigFile != "" {
		if _, err := os.Stat(conf.ConfigFile); os.IsNotExist(err) {
			//	repman.Logrus.Fatal("No config file " + conf.ConfigFile)
			repman.Logrus.Error("No config file " + conf.ConfigFile)
		}
		firstRead.SetConfigFile(conf.ConfigFile)

	} else {
		//adds config files by searching them in different folders
		firstRead.SetConfigName("config")
		if conf.WithEmbed == "OFF" {
			firstRead.AddConfigPath("/etc/replication-manager/")
		} else {
			firstRead.AddConfigPath(conf.ConfDirExtra)
		}
		firstRead.AddConfigPath(".")

		//if tarball, add config path
		if conf.WithTarball == "ON" {
			firstRead.AddConfigPath("/usr/local/replication-manager/etc")
			if _, err := os.Stat("/usr/local/replication-manager/etc/config.toml"); os.IsNotExist(err) {
				repman.Logrus.Warning("No config file /usr/local/replication-manager/etc/config.toml")
			}
		}
		//if embed, add config path
		if conf.WithEmbed == "ON" {
			if _, err := os.Stat(conf.ConfDirExtra + "/config.toml"); os.IsNotExist(err) {
				repman.Logrus.Warning("No config file " + conf.ConfDirExtra + "/config.toml ")
			}
		} else {
			if _, err := os.Stat("/etc/replication-manager/config.toml"); os.IsNotExist(err) {
				repman.Logrus.Warning("No config file /etc/replication-manager/config.toml ")
			}
		}
	}
	//default path for cluster config
	conf.ClusterConfigPath = conf.WorkingDir + "/cluster.d"

	//search for default section in config file and read
	//setEnvPrefix is case insensitive
	err := firstRead.ReadInConfig()
	repman.ConfigPathList = nil // the files this load reads, in order (the decrypt command prints them)
	if err == nil {
		repman.ConfigPathList = append(repman.ConfigPathList, firstRead.ConfigFileUsed())
		repman.Logrus.WithFields(log.Fields{
			"file": firstRead.ConfigFileUsed(),
		}).Debug("Using config file")
	} else {
		var configNotFound viper.ConfigFileNotFoundError
		if errors.As(err, &configNotFound) {
			repman.Logrus.Info("Config file not found; skipping config file read")
		} else {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Could not parse config file: %s", err)
		}
	}

	//recup tous les param set dans le default (avec les lignes de commandes)
	//err = firstRead.MergeInConfig()
	secRead := firstRead.Sub("DEFAULT")
	if secRead != nil {
		repman.DeprecatedKeys["default"] = repman.GetUsedAliasKeys(secRead, false) //get deprecated keys used in the config file (/etc/replication-manager/config.toml)
	}

	//var test config.Config
	//secRead.UnmarshalKey("default", &test)

	//fmt.Printf("REPMAN DEFAULT SECTION : %s", secRead.AllSettings())
	if secRead != nil {
		repman.DeprecatedKeys["default"] = repman.GetUsedAliasKeys(secRead, false) //get deprecated keys used in the config file (/etc/replication-manager/config.toml)
		for _, f := range secRead.AllKeys() {
			v := secRead.Get(f)
			if v != nil {
				// under its current name: a legacy name of a secret is not in the secret
				// registry, the saves would write it in clear (F9). A section setting both names
				// keeps the current one's value (initAlias)
				if config.IsAliasKey(f) && secRead.InConfig(config.CanonicalKey(f)) {
					continue
				}
				ImmuableMap[config.CanonicalKey(f)] = v
			}
		}
	}

	// the terminal sessions default off unless the orchestrator is OpenSVC: decided once the
	// orchestrator blocks are known (applyTerminalSessionDefault), on the resolved type
	_, terminalImmu := ImmuableMap["terminal-session-enabled"]
	defaultOrchestrator := conf.ProvOrchestrator
	var clusterOrchestrators []string // of the clusters of the files that do not set the key

	//Add immuatable flag from default section

	//test.PrintConf()

	//from here first read as the combination of default sections variables but not forced parameters

	// Proceed include files
	//if include is defined in a config file
	if firstRead.GetString("default.include") != "" {
		repman.Logrus.Debug("Reading default section include directory: " + firstRead.GetString("default.include"))

		if _, err := os.Stat(firstRead.GetString("default.include")); os.IsNotExist(err) {
			repman.Logrus.Warning("Include config directory does not exist " + conf.Include)
		} else {
			//if this path exist, set cluster config path to it
			conf.ClusterConfigPath = firstRead.GetString("default.include")
		}

		//load files from the include path
		files, err := os.ReadDir(conf.ClusterConfigPath)
		if err != nil {
			repman.Logrus.Debugf("No config include directory %s ", conf.ClusterConfigPath)
		}
		//read and set config from all files in the include path
		for _, f := range files {
			if !f.IsDir() && strings.HasSuffix(f.Name(), ".toml") {
				//file_name := strings.Split(f.Name(), ".")
				//cluster_name := file_name[0]
				firstRead.SetConfigName(f.Name())
				firstRead.SetConfigFile(conf.ClusterConfigPath + "/" + f.Name())
				//	viper.Debug()
				firstRead.SetEnvKeyReplacer(strings.NewReplacer("-", "_", ".", "_"))

				err := firstRead.MergeInConfig()
				if err != nil {
					repman.Logrus.Fatal("Config error in " + conf.ClusterConfigPath + "/" + f.Name() + ":" + err.Error())
				}
				repman.ConfigPathList = append(repman.ConfigPathList, conf.ClusterConfigPath+"/"+f.Name())

				//recup tous les param set dans the include
				//secRead = firstRead.Sub(cluster_name)
				//secRead.UnmarshalKey(cluster_name, &test)
			}
		}
	} else {
		repman.Logrus.Debug("No include directory in default section")
	}

	// the orchestrator blocks of the configuration files: read-only (T16), before the working
	// directory's saved file adds the blocks set at runtime
	etcOrchestrators, orchErrs := repman.orchestratorDefaults().ReadOrchestratorBlocks(firstRead, true)

	repman.ImmutableClusterList = strings.Split(repman.DiscoverClusters(firstRead), ",")

	for _, clusterName := range repman.ImmutableClusterList {
		clRead := firstRead.Sub(clusterName)
		clOrch := conf.ProvOrchestrator
		if clRead != nil {
			repman.DeprecatedKeys[clusterName] = repman.GetUsedAliasKeys(clRead, true) //get deprecated keys used in the cluster config dir (/etc/replication-manager/cluster.d)
			if v := clRead.Get("prov-orchestrator"); v != nil {
				clOrch = clRead.GetString("prov-orchestrator")
			}

			if v := clRead.Get("terminal-session-enabled"); v == nil {
				clusterOrchestrators = append(clusterOrchestrators, clOrch)
			}
		}
	}

	tmp_read := firstRead.Sub("default")
	if tmp_read != nil {
		tmp_read.Unmarshal(&conf)
	}

	// Proceed dynamic config. Default to the flag value (conf.ConfRewrite,
	// default true) when monitoring-save-config is absent from the file — a bare
	// GetBool returned false when absent and skipped the datadir saved overlays
	// at startup, silently reverting persisted per-cluster settings on restart
	// even though the save path (conf.ConfRewrite) had written them.
	monitoringSaveConfig := monitoringSaveConfigEnabled(firstRead, conf.ConfRewrite)
	envDefault := envViperForScope("DEFAULT")
	if envDefault.IsSet("monitoring-save-config") {
		monitoringSaveConfig = envDefault.GetBool("monitoring-save-config")
	}
	if slices.Contains(repman.CommandLineFlag, "monitoring-save-config") {
		monitoringSaveConfig = viper.GetViper().GetBool("monitoring-save-config")
	}
	if monitoringSaveConfig {
		//read working dir from config
		if firstRead.GetString("default.monitoring-datadir") != "" {
			conf.WorkingDir = firstRead.GetString("default.monitoring-datadir")
		}

		//read and set config from all files in the working dir
		files, err := os.ReadDir(conf.WorkingDir)
		//load files from the working dir
		if err != nil {
			repman.Logrus.Debugf("No working directory %s ", conf.WorkingDir)
		}
		// Preserve dynamic config after restart
		if _, err := os.Stat(conf.WorkingDir + "/default.toml"); os.IsNotExist(err) {
			repman.Logrus.Debugf("No monitoring overwrite default config found %s", conf.WorkingDir+"/default.toml")
		} else {
			firstRead.SetConfigFile(conf.WorkingDir + "/default.toml")
			err = firstRead.MergeInConfig()
			if err != nil {
				repman.Logrus.Error("Config error in " + conf.WorkingDir + "/default.toml" + err.Error())
			} else {
				repman.ConfigPathList = append(repman.ConfigPathList, conf.WorkingDir+"/default.toml")
			}

			// repman.Logrus.WithField("cnf", savedConf.AllSettings()).Infof("Dynamic values after merge %s", conf.WorkingDir+"/default.toml")
		}

		dynRead := viper.GetViper()
		dynRead.SetConfigType("toml")

		// // Preserve overwrite immutable config after restart
		// if _, err := os.Stat(conf.WorkingDir + "/overwrite.toml"); os.IsNotExist(err) {
		// 	repman.Logrus.Infof("No monitoring overwrite default config found %s", conf.WorkingDir+"/overwrite.toml")
		// } else {
		// 	dynRead.SetConfigFile(conf.WorkingDir + "/overwrite.toml")
		// 	err = savedRead.MergeInConfig()
		// 	if err != nil {
		// 		repman.Logrus.Error("Config error in " + conf.WorkingDir + "/overwrite.toml" + err.Error())
		// 	}
		// }

		for _, f := range files {
			if f.IsDir() && f.Name() != "graphite" && f.Name() != ".pull" && f.Name() != ".git" && f.Name() != ".config" && f.Name() != ".tmp" {
				firstRead.SetConfigName(f.Name())
				dynRead.SetConfigName("overwrite-" + f.Name())
				if _, err := os.Stat(conf.WorkingDir + "/" + f.Name() + "/" + f.Name() + ".toml"); os.IsNotExist(err) || f.Name() == "overwrite" {
					if f.Name() != "overwrite" {
						repman.Logrus.Debug("No monitoring saved config found " + conf.WorkingDir + "/" + f.Name() + "/" + f.Name() + ".toml")
					}

				} else {
					repman.Logrus.Infof("Parsing saved config from working directory %s ", conf.WorkingDir+"/"+f.Name()+"/"+f.Name()+".toml")
					firstRead.SetConfigFile(conf.WorkingDir + "/" + f.Name() + "/" + f.Name() + ".toml")
					err := firstRead.MergeInConfig()
					if err != nil {
						repman.Logrus.Fatal("Config error in " + conf.WorkingDir + "/" + f.Name() + "/" + f.Name() + ".toml" + ":" + err.Error())
					}
					repman.ConfigPathList = append(repman.ConfigPathList, conf.WorkingDir+"/"+f.Name()+"/"+f.Name()+".toml")
				}
			}
		}

		//to read and set cloud18.toml config file if exist
		if _, err := os.Stat(conf.WorkingDir + "/.pull/cloud18.toml"); os.IsNotExist(err) {
			repman.Logrus.Debugf("No cloud18 config found %s", conf.WorkingDir+"/.pull/cloud18.toml")
		} else if tmp_read == nil {
			// no [default] section: firstRead.Sub("default") is nil, merging into it panicked
			repman.Logrus.Warningf("Cloud18 config %s not merged: the configuration has no [default] section", conf.WorkingDir+"/.pull/cloud18.toml")
		} else {
			tmp_read.SetConfigFile(conf.WorkingDir + "/.pull/cloud18.toml")
			err := tmp_read.MergeInConfig()
			if err != nil {
				repman.Logrus.Error("Config error in " + conf.WorkingDir + "/.pull/cloud18.toml:" + err.Error())
			} else {
				repman.ConfigPathList = append(repman.ConfigPathList, conf.WorkingDir+"/.pull/cloud18.toml")
			}
		}

	} else {
		repman.Logrus.Warning("No monitoring-save-config variable in default section; config change lost on restart")
	}

	//contain a list of cluster name
	var strClusters string
	strClusters = cfgGroup

	//if cluster name is empty, go discover cluster
	if strClusters == "" {
		// Discovering the clusters from all merged conf files build clusterDiscovery map
		strClusters = repman.DiscoverClusters(firstRead)
		repman.Logrus.WithField("clusters", strClusters).Debugf("Clusters discovered: %s", strClusters)
	}
	if strClusters == "" {
		// No cluster section: the [Default] section is the cluster "default", as before 3.1.17.
		// It is the one-cluster configuration the documentation describes (database hosts in
		// [Default]), and on a fresh install (no host yet) it lets the instance start, serve the
		// GUI and the API (whose logins are checked against the clusters' users) and be registered
		// before the first database is declared: never a crash loop at the first start.
		strClusters = "default"
		if strings.TrimSpace(firstRead.GetString("default.db-servers-hosts")) == "" {
			repman.Logrus.Info("No cluster configured yet: the instance starts with the empty cluster default; declare your databases in the GUI or in a cluster section")
		}
	}

	cfgGroupIndex = 0
	configKeys := repman.defaultConfigKeys()
	//extract the default section of the config files
	cf1 := firstRead.Sub("default")

	//cf1.Debug()
	if cf1 == nil {
		repman.Logrus.Warning("config.toml has no [default] configuration group and config group has not been specified")
	} else {
		//save all default section in conf
		cf1.SetEnvKeyReplacer(strings.NewReplacer("-", "_", ".", "_"))
		cf1.SetEnvPrefix(config.EnvScopePrefix("DEFAULT"))
		cf1.AutomaticEnv()
		repman.initAlias(cf1)
		cf1.Unmarshal(&conf)
	}

	if err := repman.applyViperOverrides(&conf, envViperForScope("DEFAULT"), configKeys); err != nil {
		repman.Logrus.WithError(err).Warn("Failed to apply default env overrides")
	}
	repman.applyViperOverridesToMap(ImmuableMap, envViperForScope("DEFAULT"), configKeys)
	if err := repman.applyViperOverrides(&conf, viper.GetViper(), repman.CommandLineFlag); err != nil {
		repman.Logrus.WithError(err).Warn("Failed to apply command-line overrides")
	}
	repman.applyViperOverridesToMap(ImmuableMap, viper.GetViper(), repman.CommandLineFlag)
	if !repman.hasExplicitWorkingDir(cf1) {
		if repman.OsUser != nil && repman.OsUser.Uid != "0" {
			conf.WorkingDir = filepath.Join(repman.OsUser.HomeDir, ".local", "replication-manager", "data")
			conf.ClusterConfigPath = filepath.Join(conf.WorkingDir, "cluster.d")
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Defaulting working directory to %s for non-root user", conf.WorkingDir)
			if repman.ReadOnlyCommand {
				// the decrypt command only reads
			} else if err := os.MkdirAll(conf.WorkingDir, 0o755); err != nil {
				repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Failed to ensure working directory %s: %v", conf.WorkingDir, err)
			}
		}
	}

	//if dynamic config, load modified parameter from the saved config
	if cf1 != nil && conf.ConfRewrite {

		cf3 := firstRead.Sub("saved-default")

		//cf4 := repman.CleanupDynamicConfig(clustImmuableMap, cf3)
		if cf3 == nil {
			repman.Logrus.WithField("group", "default").Debug("Could not parse saved configuration group")
		} else {
			for _, f := range cf3.AllKeys() {
				v, ok := ImmuableMap[config.CanonicalKey(f)]
				if ok {
					cf3.Set(f, v)
				}
			}
			repman.initAlias(cf3)
			cf3.Unmarshal(&conf)
			//to add flag in cluster dynamic map only if not defined yet or if the flag value read is diff from immuable flag value
			for _, key := range cf3.AllKeys() {
				v := cf3.Get(key)
				if v != nil {
					f := config.CanonicalKey(key) // a legacy name's value under the current name
					imm_v, ok := ImmuableMap[f]
					if ok && !reflect.DeepEqual(imm_v, v) { // DeepEqual: a list value (the archive tables, #2077) panics with !=
						DynamicMap[f] = v
					}
					if !ok {
						DynamicMap[f] = v
					}

				}

			}
		}
	}

	// Generate default keygen (never for the decrypt command: ReadOnlyCommand)
	if repman.ReadOnlyCommand {
		conf.FindExistingKey(repman.Logrus) // the decrypt command: look, never create
	} else {
		conf.GenerateKey(repman.Logrus)
	}
	k, _ := conf.LoadEncrytionKey()
	if err := conf.KeyUnreadable(); err != nil {
		// the file is there and gives no key to encrypt with: no secret is saved, GERR007 says it
		// at each tick
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, config.GlobalError["GERR007"], conf.MonitoringKeyPath, err)
	} else if k == nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "No existing password encryption key in global section")
	}
	// the server's credential stores: read from [default] and [saved-default] only
	conf.LoadServerSecretKvs()
	*repman.Conf = conf

	//	backupvipersave := viper.GetViper()

	//set cluster list
	repman.ClusterList = strings.Split(strClusters, ",")
	if !repman.ReadOnlyCommand {
		repman.removeLegacyP12Pem()
	}
	repman.ImmuableFlagMaps["default"] = ImmuableMap
	repman.DynamicFlagMaps["default"] = DynamicMap
	conf.ImmuableFlagMap = ImmuableMap
	conf.DynamicFlagMap = DynamicMap

	//load config file from git hub
	conf.DecryptSecretsFromConfig()

	githelper.Logrus = repman.Logrus

	if init_git {
		repman.InitGitConfig(&conf)
	}

	peerPassword := conf.GetDecryptedPassword("git-password", conf.Secrets.Get("cloud18-gitlab-password").Value)
	if conf.Cloud18PasswordRealmOnly() {
		peerPassword = "" // the kept Cloud18 password goes to the realm only
	}
	repman.PeerManager.SetPeerCredentials(conf.Cloud18GitUser, peerPassword)
	repman.PeerManager.SetPeerBearer(repman.instancePeerLogin)
	repman.PeerManager.SetApiPublicURL(conf.APIPublicURL)

	// the orchestrator blocks: those of the configuration files, then those set at runtime
	// (default.toml), their secrets held encrypted (F9)
	conf.SetOrchestratorBlocks(repman.loadOrchestratorBlocks(&conf, firstRead, etcOrchestrators, orchErrs))
	applyTerminalSessionDefault(&conf, terminalImmu, DynamicMap, defaultOrchestrator, clusterOrchestrators)
	*repman.Conf = conf

	//add config from cluster to the config map
	for _, cl := range repman.ClusterList {
		//vipersave := backupvipersave
		confs[cl] = repman.GetClusterConfig(firstRead, ImmuableMap, DynamicMap, cl, conf)
		cfgGroupIndex++
	}

	cfgGroupIndex--
	repman.Logrus.WithField("cluster", repman.ClusterList[cfgGroupIndex]).Debug("Default Cluster set")

	//fmt.Printf("%+v\n", firstRead.AllSettings())
	repman.Confs = confs
	*repman.Conf = conf
	repman.ViperConfig = firstRead
	repman.ConfigManager.UpdateLoggerConfig("default", repman.Conf)
	repman.PeerManager.SetInterval(repman.Conf.Cloud18HealthRefreshInterval)

	if init_git {
		// The licences the instance holds (the -pull's licence file, or cloud18-license-file, and
		// the licence plugin): they decide whether a commercial plugin starts (T34). With
		// cloud18-license-file (air-gapped / PCI) the licence is also the courier of the plan.
		repman.readInstanceLicence()
		if repman.Conf.Cloud18LicenseFile == "" {
			// Sync the CRM's current plan for this URI so a node booting with cloud18
			// already set (e.g. a copied config, or a second node registering against
			// an already-subscribed URI) doesn't stay stuck on a stale local plan.
			// Must run after *repman.Conf = conf above, since it persists directly onto
			// repman.Conf — any earlier and this assignment would clobber it back to
			// the stale pre-sync value. Best-effort: see syncSubscriptionPlanFromCRM.
			repman.syncSubscriptionPlanFromCRM()
		}
	}
}

// applyTerminalSessionDefault turns the terminal sessions off when an orchestrator in use is
// not OpenSVC, on the type each value resolves to (a block of type opensvc is OpenSVC): the
// default section's unless terminal-session-enabled is immutable, a cluster's of the files that
// does not set the key itself. A value saved at runtime (dynamic) is the operator's and stays.
func applyTerminalSessionDefault(conf *config.Config, immutable bool, dynamic map[string]interface{}, defaultOrchestrator string, clusterOrchestrators []string) {
	if _, ok := dynamic["terminal-session-enabled"]; ok {
		return
	}
	openSVC := func(value string) bool { return conf.OrchestratorTypeOf(value) == config.ConstOrchestratorOpenSVC }
	if !immutable && !openSVC(defaultOrchestrator) {
		conf.TerminalSessionEnabled = false
	}
	for _, o := range clusterOrchestrators {
		if !openSVC(o) {
			conf.TerminalSessionEnabled = false
		}
	}
}

func (repman *ReplicationManager) GetClusterConfig(firstRead *viper.Viper, ImmuableMap map[string]interface{}, DynamicMap map[string]interface{}, cluster string, conf config.Config) config.Config {
	confs := new(config.ConfVersion)
	clustImmuableMap := make(map[string]interface{})
	clustDynamicMap := make(map[string]interface{})

	//to copy default immuable flag in the immuable flag cluster map; an instance-default key
	// ([Default] prov-orchestrator) is not a pin of the cluster's own saved value (#2657)
	for k, v := range config.ClusterImmutableFromDefault(config.CopyImmuableFlags(ImmuableMap)) {
		clustImmuableMap[k] = v
	}

	//to copy default dynamic flag in the dynamic flag cluster map
	for k, v := range config.CopyDynamicFlags(DynamicMap) {
		clustDynamicMap[k] = v
	}

	//Add immuatable flag from command line
	for _, f := range repman.CommandLineFlag {
		v := firstRead.Get(f)
		if v != nil {
			clustImmuableMap[f] = v
		}

	}

	//set the default config
	clusterconf := conf

	//conf.PrintConf()

	//if name cluster is defined
	if cluster != "" {
		repman.Logrus.WithField("group", cluster).Debug("Reading configuration group")

		//extract the cluster config from the viper
		cf2 := firstRead.Sub(cluster)

		if cf2 == nil {
			repman.Logrus.WithField("group", cluster).Debugf("Could not parse configuration group")
		} else {
			cf2.SetEnvKeyReplacer(strings.NewReplacer("-", "_", ".", "_"))
			cf2.SetEnvPrefix(config.EnvScopePrefix(cluster))
			cf2.AutomaticEnv()
			repman.initAlias(cf2)
			cf2.Unmarshal(&clusterconf)
			//fmt.Printf("saved conf :")
			//clusterconf.PrintConf()
			//Add immuatable flag from cluster section
			// AllKeys lists every legacy name the aliases register, and Get resolves it to the
			// current key's value: kept under the current name only, or a legacy name of a
			// secret (rpluser) reached immutable.toml and the config repo in clear (F9)
			for _, f := range cf2.AllKeys() {
				v := cf2.Get(f)
				if v != nil {
					// a section setting both names: viper resolves both to one value, so
					// whichever comes last writes the same value
					clustImmuableMap[config.CanonicalKey(f)] = v
				}

			}
		}

		configKeys := repman.defaultConfigKeys()
		if err := repman.applyViperOverrides(&clusterconf, envViperForScope(cluster), configKeys); err != nil {
			repman.Logrus.WithError(err).Warn("Failed to apply cluster env overrides")
		}
		repman.applyViperOverridesToMap(clustImmuableMap, envViperForScope(cluster), configKeys)
		if err := repman.applyViperOverrides(&clusterconf, viper.GetViper(), repman.CommandLineFlag); err != nil {
			repman.Logrus.WithError(err).Warn("Failed to apply command-line overrides")
		}
		repman.applyViperOverridesToMap(clustImmuableMap, viper.GetViper(), repman.CommandLineFlag)

		// the instance's values of the type-scoped keys (prov-orchestrator-cluster,
		// prov-net-cni-cluster) reach the clusters of the instance's type only (#2681)
		repman.scopeInstanceOrchestratorKeys(&clusterconf, conf, firstRead, cf2, cluster, ImmuableMap, clustImmuableMap, clustDynamicMap)

		//clusterconf.PrintConf()

		//store default cluster config in immutable config (all parameter set in default and cluster section, default value and command line)
		confs.ConfImmuable = clusterconf

		//fmt.Printf("%+v\n", cf2.AllSettings())
		//if dynamic config, load modified parameter from the saved config.
		// Deliberately NOT gated on cf2 (the static cluster section):
		// dynamically-created clusters exist only through their
		// saved-<name> section — gating on cf2 made them lose their entire
		// persisted config at every restart (secrets regenerated, restic
		// paths and ACLs rebuilt from defaults each boot).
		if clusterconf.ConfRewrite {

			cf3 := firstRead.Sub("saved-" + cluster)

			//cf4 := repman.CleanupDynamicConfig(clustImmuableMap, cf3)
			if cf3 == nil {
				repman.Logrus.WithField("group", cluster).Debug("Could not parse saved configuration group")
			} else {
				for _, f := range cf3.AllKeys() {
					v, ok := clustImmuableMap[config.CanonicalKey(f)]
					if ok {
						cf3.Set(f, v)
					}
				}
				repman.initAlias(cf3)
				cf3.Unmarshal(&clusterconf)
				//to add flag in cluster dynamic map only if not defined yet or if the flag value read is diff from immuable flag value
				for _, key := range cf3.AllKeys() {
					v := cf3.Get(key)
					if v != nil {
						f := config.CanonicalKey(key) // a legacy name's value under the current name
						imm_v, ok := clustImmuableMap[f]
						if ok && !reflect.DeepEqual(imm_v, v) { // DeepEqual: a list value (the archive tables, #2077) panics with !=
							clustDynamicMap[f] = v
						}
						if !ok {
							clustDynamicMap[f] = v
						}

					}

				}
			}
			confs.ConfDynamic = clusterconf

		}

		confs.ConfInit = clusterconf
		//fmt.Printf("init conf : ")
		//clusterconf.PrintConf()

		// Publish all three maps together, once, under repman's lock: this
		// function is reachable concurrently from live cluster reload
		// (ReconstructLiveClusterConfig) as well as startup/import paths, and
		// clustImmuableMap/clustDynamicMap are plain maps -- an unguarded
		// write here races with any concurrent reader of
		// ImmuableFlagMaps/DynamicFlagMaps/VersionConfs (e.g. a different
		// cluster's reload, or ReloadClusterConfig reading this one).
		// Publishing once, after all mutation above is done, also avoids
		// exposing a partially-populated clustDynamicMap the way the old
		// early assignment (before the saved-config loop above) did.
		repman.Lock()
		repman.ImmuableFlagMaps[cluster] = clustImmuableMap
		repman.DynamicFlagMaps[cluster] = clustDynamicMap
		repman.VersionConfs[cluster] = confs
		repman.Unlock()
	}
	// a cluster never holds the server's credential stores, whatever its section says
	clusterconf.ServerSecretKvs = nil
	// prov-orchestrator names a block or a type (ORCHESTRATOR_INTERFACE.md 3.2)
	if err := clusterconf.ResolveOrchestrator(clusterconf.ProvOrchestrator); err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Cluster %s: %s: no provisioning action until it names an orchestrator", cluster, err)
	}
	return clusterconf
}

// scopeInstanceOrchestratorKeys applies the type scope of the instance's orchestrator values
// (config.ScopeInstanceOrchestratorKeysAtLoad, #2681) to the config of cluster being built,
// before its saved section is read: clusterconf and the cluster's maps (imm, dyn) as built so
// far, instance the instance's config and instanceImm its immutable map. The cluster's type is
// the prov-orchestrator it will resolve: its own section's (immutable), else its saved one's,
// else the instance's.
func (repman *ReplicationManager) scopeInstanceOrchestratorKeys(clusterconf *config.Config, instance config.Config, firstRead *viper.Viper, own *viper.Viper, cluster string, instanceImm, imm, dyn map[string]interface{}) {
	orch := clusterconf.ProvOrchestrator
	if v, ok := imm["prov-orchestrator"]; ok && v != nil {
		orch = fmt.Sprintf("%v", v)
	} else if clusterconf.ConfRewrite {
		if saved := firstRead.Sub("saved-" + cluster); saved != nil && saved.IsSet("prov-orchestrator") {
			orch = saved.GetString("prov-orchestrator")
		}
	}
	env := envViperForScope(cluster)
	ownKey := func(k string) bool {
		return (own != nil && own.IsSet(k)) || env.IsSet(k)
	}
	clusterconf.ScopeInstanceOrchestratorKeysAtLoad(instance.InstanceOrchestratorTypeOf(instanceImm), instance.OrchestratorTypeOf(orch), imm, dyn, ownKey)
}

func (repman *ReplicationManager) PushConfigToBackupDir() {
	var err error
	repman.IsExportPush = true
	defer func() {
		repman.IsExportPush = false
	}()

	if repman.Conf.WithEmbed == "ON" {
		return
	}

	if WithArbitration == "ON" {
		return
	}

	srcDir := repman.Conf.WorkingDir
	dstDir := repman.Conf.ConfDirBackup

	_, err = os.Stat(srcDir)
	if err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Config : error accessing source dir (%s): %s", srcDir, err)
		return
	}

	_, err = os.Stat(dstDir)
	if os.IsNotExist(err) {
		err = os.MkdirAll(dstDir, 0755)
		if err != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Config : error creating destination dir (%s)  : %s", dstDir, err)
			return
		}
	}

	err = misc.CopyFilesWithSuffix(srcDir, dstDir, ".toml")
	if err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Config : error copying *.toml files to destination dir (%s)  : %s", dstDir, err)
		return
	}

	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlDbg, "Config : Success copying *.toml files to destination dir :%s", dstDir)

}

/*
func CleanupDynamicConfig(clustImmuableMap map[string]interface{}, cf viper.Viper, cluster string) viper.Viper {
	//if admin change immuable value that is already saved in dynamic config, we need to remove it before parse
	for _, f := range cf.AllKeys() {
		_, ok := clustImmuableMap[f]
		if ok {
			delete(cf.Get(f).(map[string]interface{}), f)
		}

	}

}*/

// initAlias reads each legacy name (GetKeyAliasMap) as its current key. A section that sets both
// keeps the current key's value: viper's alias moves the legacy value over it, so the current
// value is put back above it (the new key wins).
func (repman *ReplicationManager) initAlias(v *viper.Viper) {
	aliasMap := config.GetKeyAliasMap()

	for oldName, newName := range aliasMap {
		if v.InConfig(oldName) && v.InConfig(newName) {
			keep := v.Get(newName)
			v.RegisterAlias(oldName, newName)
			v.Set(newName, keep)
			continue
		}
		v.RegisterAlias(oldName, newName)
	}
}

func (repman *ReplicationManager) HasGlobalAliasKey(key string) bool {
	if _, ok := repman.DeprecatedKeys["default"]; ok {
		if _, found := repman.DeprecatedKeys["default"][key]; found {
			return true
		}
	}
	return false
}

func (repman *ReplicationManager) GetUsedAliasKeys(v *viper.Viper, cluster bool) map[string]bool {
	aliasMap := config.GetKeyAliasMap()
	allKeys := v.AllKeys()
	found := make(map[string]bool)

	for _, key := range allKeys {
		// get leaf key
		leaf := key
		if i := strings.LastIndex(key, "."); i != -1 {
			leaf = key[i+1:]
		}

		// check alias
		if _, ok := aliasMap[leaf]; ok {
			if cluster && repman.HasGlobalAliasKey(leaf) {
				continue
			}
			found[leaf] = true
		}
	}

	return found
}

func (repman *ReplicationManager) InitRestic() error {
	os.Setenv("AWS_ACCESS_KEY_ID", repman.Conf.BackupResticAwsAccessKeyId)
	os.Setenv("AWS_SECRET_ACCESS_KEY", repman.Conf.GetDecryptedValue("backup-restic-aws-access-secret"))
	os.Setenv("RESTIC_REPOSITORY", repman.Conf.BackupResticRepository)
	os.Setenv("RESTIC_PASSWORD", repman.Conf.GetDecryptedValue("backup-restic-password"))
	//os.Setenv("RESTIC_FORGET_ARGS", repman.Conf.BackupResticStoragePolicy)
	return nil
}

func (repman *ReplicationManager) InitUser() {
	var err error
	var currentUser *user.User
	// Get the current user
	currentUser, err = user.Current()
	if err != nil {
		log.Errorf("Error getting current user: %v", err)
		return
	}

	repman.OsUser = currentUser
}

func (repman *ReplicationManager) LimitPrivileges() {
	var err error
	var targetUser *user.User

	for !repman.IsHttpListenerReady || !repman.IsApiListenerReady {
		time.Sleep(100 * time.Millisecond)
	}

	// Check if the current user is root (UID 0)
	if repman.OsUser.Uid == "0" {
		if repman.Conf.MonitoringSystemUser != "" {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Switching from root to less privileged user: %s", repman.Conf.MonitoringSystemUser)

			// Lookup the user you want to switch to
			targetUser, err = user.Lookup(repman.Conf.MonitoringSystemUser)
			if err != nil {
				repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error looking up user: %v", err)
				return
			}

			// Get the user's UID and GID
			uid := targetUser.Uid
			gid := targetUser.Gid

			// Convert UID and GID to integers
			uidInt, err := strconv.Atoi(uid)
			if err != nil {
				repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error converting UID: %v", err)
				return
			}
			gidInt, err := strconv.Atoi(gid)
			if err != nil {
				repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error converting GID: %v", err)
				return
			}

			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Setting uid and gid to target user: %s, uid: %d, gid: %d", targetUser.Username, uidInt, gidInt)

			// Compatibility with old version, for files with root level permission in workingdir
			misc.ChownR(repman.Conf.WorkingDir, uidInt, gidInt)

			// repman.Conf.LogFile (and its derived security/workload/schema/
			// maintenance siblings) live outside WorkingDir by default, so the
			// chown above never reaches them. Their write fds, opened while
			// still root, keep working across the Setuid/Setgid below — but any
			// fresh open (e.g. the log-history API re-reading them) re-checks
			// permissions under the target user and fails with "permission
			// denied" unless ownership is also transferred here.
			if repman.Conf.LogFile != "" {
				// All five siblings live in the same directory, so this reads
				// it once and matches all five against that one listing —
				// see ChownHistoryFilesBatch — instead of each of the five
				// ChownHistoryFiles calls this replaced independently
				// re-reading that same directory.
				if err := s18log.ChownHistoryFilesBatch([]string{
					repman.Conf.LogFile,
					securityLogPath(repman.Conf.LogFile),
					workloadLogPath(repman.Conf.LogFile),
					schemaLogPath(repman.Conf.LogFile),
					maintenanceLogPath(repman.Conf.LogFile),
				}, uidInt, gidInt); err != nil {
					repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Could not chown log history files to %s: %v", targetUser.Username, err)
				}
			}

			// the /etc credential writer stays root: started before the drop
			repman.startEtcWriter(true, uidInt, gidInt)

			// Set GID (Group ID)
			err = syscall.Setgid(gidInt)
			if err != nil {
				repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error setting GID: %v", err)
				repman.keepRootEtcWriter()
				return
			}

			// Set UID (User ID)
			err = syscall.Setuid(uidInt)
			if err != nil {
				repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error setting UID: %v", err)
				repman.keepRootEtcWriter()
				return
			}

			//Should reassign manually because user.Current() locked to init value
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Set GID and UID success without error. Store user as current OS User")
			repman.OsUser = targetUser
			backdir := repman.OsUser.HomeDir + "/.config/replication-manager/recover"
			extradir := repman.OsUser.HomeDir + "/.config/replication-manager/etc"
			if err = misc.TryOpenFile(repman.Conf.ConfDirBackup+"/testfile", os.O_WRONLY|os.O_CREATE, 0600, true); err != nil {
				repman.Conf.ConfDirBackup = backdir
				repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Changing config backup dir to %s due to privilege", repman.Conf.ConfDirBackup)
			}
			if err = misc.TryOpenFile(repman.Conf.ConfDirExtra+"/testfile", os.O_WRONLY|os.O_CREATE, 0600, true); err != nil {
				repman.Conf.ConfDirExtra = extradir
				repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Changing extra config dir to %s due to privilege", repman.Conf.ConfDirExtra)
			}

			repman.Lock()
			// Move backupdir if not writable
			for cl, cnf := range repman.Confs {
				if err = misc.TryOpenFile(cnf.ConfDirBackup+"/testfile", os.O_WRONLY|os.O_CREATE, 0600, true); err != nil {
					cnf.ConfDirBackup = backdir
					repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Changing cluster %s config backup dir to %s due to privilege", cl, repman.Conf.ConfDirBackup)

				}
				if err = misc.TryOpenFile(cnf.ConfDirExtra+"/testfile", os.O_WRONLY|os.O_CREATE, 0600, true); err != nil {
					cnf.ConfDirExtra = extradir
					repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Changing cluster %s extra config dir to %s due to privilege", cl, repman.Conf.ConfDirExtra)
				}
				repman.Confs[cl] = cnf
			}
			repman.Unlock()
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Running as user: %s", repman.OsUser.Username)
		} else {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Running as root as no user defined in --user flag")
			// root all along: this process writes the rotated credentials in /etc itself
			repman.startEtcWriter(false, 0, 0)
		}
	} else {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Unable to change non-root user, current user: %s", repman.OsUser.Username)
	}
}

func (repman *ReplicationManager) GetExpectedUser() *user.User {
	ExpectedUser := repman.OsUser

	if repman.OsUser.Uid == "0" && repman.Conf.MonitoringSystemUser != "" {
		u, err := user.Lookup(repman.Conf.MonitoringSystemUser)
		if err == nil {
			ExpectedUser = u
		}
	}

	return ExpectedUser
}

func (repman *ReplicationManager) ReloadOpenSVCStats() {
	if repman.inFetchOpenSVCStats {
		return
	}

	repman.inFetchOpenSVCStats = true
	defer func() { repman.inFetchOpenSVCStats = false }()

	if repman.Conf.OrchestratorTypeOf(repman.Conf.ProvOrchestrator) == "opensvc" {
		globalstat := make([]opensvc.DaemonNodeStats, 0)
		fetched := false

		for _, cl := range repman.Clusters {
			if cl.Conf.ProvOrchestrator == "opensvc" {
				if cl.Conf.ProvHost == repman.Conf.ProvHost {
					if !fetched {
						svc := cl.OpenSVCConnect()
						stats, err := svc.GetDaemonNodeStats()
						if err == nil {
							globalstat = stats
							fetched = true
						}

						repman.OpenSVCStats.Swap(globalstat)
					}
					cl.OpenSVCStats.Swap(globalstat)
				} else {
					clstats := make([]opensvc.DaemonNodeStats, 0)
					svc := cl.OpenSVCConnect()
					stats, err2 := svc.GetDaemonNodeStats()
					if err2 == nil {
						clstats = stats
					}
					cl.OpenSVCStats.Swap(clstats)
				}
			}
		}
	}
}

func (repman *ReplicationManager) Run() error {
	var err error

	if repman.isInitMailEnabled() {
		repman.InitMailer()
	}

	// Defer to recover and log panics
	defer repman.LogPanicToFile()
	if err := repman.applyWebhookPolicy(); err != nil {
		repman.Logrus.Warnf("alert-webhook-allowed-networks not applied: %s", err)
	}
	repman.globalScheduler = cron.New()

	ExpectedUser := repman.GetExpectedUser()

	repman.Version = Version
	repman.Fullversion = FullVersion
	repman.Arch = GoArch
	repman.Os = GoOS
	repman.MemProfile = memprofile
	repman.CpuProfile = cpuprofile
	repman.cApiLog = clog.New()
	repman.clog = clog.New()
	// Guarded: SetDefaultFlags already allocates this map before InitConfig runs, and
	// InitConfig's subscription-plan sync may have already populated it with real
	// checksums. Overwriting unconditionally here would discard that work and force
	// the next SaveGlobalConfigs call to see a spurious checksum miss.
	if repman.CheckSumConfig == nil {
		repman.CheckSumConfig = make(map[string]hash.Hash)
	}
	repman.ApiLogAdapter = NewApiLogAdapter(repman.Conf.APIErrorSuppress, repman.Conf.APIErrorLimit, repman.Conf.APIErrorLimitDuration, repman.Conf.APIErrorDisregardPort)
	repman.InitWebTTY()
	repman.DiskStatManager = misc.NewDiskStatManager()

	// Initialize instance-wide shared resources for all clusters
	repman.serverGlobals = &cluster.ServerGlobals{
		IssueAppAPIToken:   repman.issueAppAPIToken,
		RevokeAppAPIToken:  repman.revokeAppAPIToken,
		ServerSecrets:      repman.serverSecretLevel(),
		CheckServerSecrets: repman.reloadServerVersionsFromPeer, AdoptServerVersions: repman.adoptServerVersionsFromCluster, ServerStoresBehind: repman.ServerKvBehind,
		Cloud18Registered: repman.cloud18Registered,
	}
	if repman.Conf.BackupConcurrentSlots > 0 {
		repman.serverGlobals.BackupSemaphore = make(chan struct{}, repman.Conf.BackupConcurrentSlots)
	}

	repman.LoadPeerJson()
	repman.LoadPartnersJson()
	repman.LoadMarketplaceCatalogue()
	repman.UpdateLocalPeer()
	// the plan the back office delivered, then the partners hidden on it (cloud18-hidden-partners)
	repman.readCloud18PullState()
	repman.reconcileHiddenPartners()

	repman.clog.SetLevel(config.ToLogrusLevel(repman.Conf.LogGraphiteLevel))
	if repman.CpuProfile != "" {
		fcpupprof, err := os.Create(repman.CpuProfile)
		if err != nil {
			repman.Logrus.Fatal(err)
		}
		pprof.StartCPUProfile(fcpupprof)

	}

	repman.Clusters = make(map[string]*cluster.Cluster)
	repman.UUID = misc.GetUUID()
	repman.StartTime = time.Now()
	if repman.Conf.Arbitration {
		repman.Status = ConstMonitorStandby
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlInfo, "Server starting in standby mode (arbitration enabled)")
	} else {
		repman.Status = ConstMonitorActif
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlInfo, "Server starting in active mode (no arbitration)")
	}
	repman.SplitBrain = false
	repman.Hostname, err = os.Hostname()
	regtest := new(regtest.RegTest)
	repman.Tests = regtest.GetTests()
	if err != nil {
		repman.Logrus.Fatalln("ERROR: replication-manager could not get hostname from system")
	}
	repman.takeServerConfigFileCredentials()
	// the server credential stores get every server secret's current version
	repman.startServerKvPass()

	if repman.Conf.LogSyslog {
		hook, err := lSyslog.NewSyslogHook("udp", "localhost:514", syslog.LOG_INFO, "")
		if err == nil {
			repman.Logrus.AddHook(hook)
		}
	}

	if repman.Conf.LogLevel > 1 {
		repman.Logrus.SetLevel(log.DebugLevel)
	}

	if repman.Conf.LogFile != "" {
		repman.Logrus.WithField("version", repman.Version).Info("Log to file: " + repman.Conf.LogFile)
		hook, err := s18log.NewRotateFileHook(s18log.RotateFileConfig{
			Filename:   repman.Conf.LogFile,
			MaxSize:    repman.Conf.LogRotateMaxSize,
			MaxBackups: repman.Conf.LogRotateMaxBackup,
			MaxAge:     repman.Conf.LogRotateMaxAge,
			Level:      config.ToLogrusLevel(repman.Conf.LogFileLevel),
			Formatter: &log.TextFormatter{
				DisableColors: true,
				// Same zoneless format as every other log file this process
				// writes (security/workload/schema/maintenance/graphite,
				// below) and as origin/develop always used here. This file is
				// also the only one ReadHistory (utils/s18log/history.go)
				// parses back for the GUI's log-history Since/Until
				// filtering — see historyTimestampLayout there. A zoneless
				// layout parses as a fictional-but-consistent UTC on both
				// this side and the picker's query bound (see
				// datetimeLocalToRFC3339 in Logs/index.jsx), so relative
				// ordering/filtering is correct without needing to know or
				// carry the server's real offset.
				TimestampFormat: "2006-01-02 15:04:05",
				FullTimestamp:   true,
			},
		})
		if err != nil {
			repman.Logrus.WithError(err).Error("Can't init log file")
		}
		repman.Logrus.AddHook(hook)
		repman.fileHook = hook
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Log to file: %s", repman.Conf.LogFile)

		// Security log — same rotation settings, separate file alongside the main log.
		// Path is derived by inserting "-security" before the log file extension.
		secLogFile := securityLogPath(repman.Conf.LogFile)
		secLogger := log.New()
		secLogger.SetLevel(log.InfoLevel)
		secLogger.SetFormatter(&log.TextFormatter{DisableColors: true})
		secHook, secErr := s18log.NewRotateFileHook(s18log.RotateFileConfig{
			Filename:   secLogFile,
			MaxSize:    repman.Conf.LogRotateMaxSize,
			MaxBackups: repman.Conf.LogRotateMaxBackup,
			MaxAge:     repman.Conf.LogRotateMaxAge,
			Level:      log.InfoLevel,
			Formatter: &log.TextFormatter{
				DisableColors:   true,
				TimestampFormat: "2006-01-02 15:04:05",
				FullTimestamp:   true,
			},
		})
		if secErr != nil {
			repman.Logrus.WithError(secErr).Warn("Can't init security log file, security events will only appear in main log")
		} else {
			secLogger.AddHook(secHook)
			repman.SecurityLogrus = secLogger
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Security log to file: %s", secLogFile)
		}

		// Workload log — same rotation settings, separate file for performance spike events.
		wrkLogFile := workloadLogPath(repman.Conf.LogFile)
		wrkLogger := log.New()
		wrkLogger.SetLevel(log.InfoLevel)
		wrkLogger.SetFormatter(&log.TextFormatter{DisableColors: true})
		wrkHook, wrkErr := s18log.NewRotateFileHook(s18log.RotateFileConfig{
			Filename:   wrkLogFile,
			MaxSize:    repman.Conf.LogRotateMaxSize,
			MaxBackups: repman.Conf.LogRotateMaxBackup,
			MaxAge:     repman.Conf.LogRotateMaxAge,
			Level:      log.InfoLevel,
			Formatter: &log.TextFormatter{
				DisableColors:   true,
				TimestampFormat: "2006-01-02 15:04:05",
				FullTimestamp:   true,
			},
		})
		if wrkErr != nil {
			repman.Logrus.WithError(wrkErr).Warn("Can't init workload log file, workload events will only appear in main log")
		} else {
			wrkLogger.AddHook(wrkHook)
			repman.WorkloadLogrus = wrkLogger
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Workload log to file: %s", wrkLogFile)
		}

		// Schema log — same rotation settings, separate file for schema advisory events.
		schLogFile := schemaLogPath(repman.Conf.LogFile)
		schLogger := log.New()
		schLogger.SetLevel(log.InfoLevel)
		schLogger.SetFormatter(&log.TextFormatter{DisableColors: true})
		schHook, schErr := s18log.NewRotateFileHook(s18log.RotateFileConfig{
			Filename:   schLogFile,
			MaxSize:    repman.Conf.LogRotateMaxSize,
			MaxBackups: repman.Conf.LogRotateMaxBackup,
			MaxAge:     repman.Conf.LogRotateMaxAge,
			Level:      log.InfoLevel,
			Formatter: &log.TextFormatter{
				DisableColors:   true,
				TimestampFormat: "2006-01-02 15:04:05",
				FullTimestamp:   true,
			},
		})
		if schErr != nil {
			repman.Logrus.WithError(schErr).Warn("Can't init schema log file, schema events will only appear in main log")
		} else {
			schLogger.AddHook(schHook)
			repman.SchemaLogrus = schLogger
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Schema log to file: %s", schLogFile)
		}

		// Maintenance log — backup, SST, task execution, purge, orchestrator events.
		mntLogFile := maintenanceLogPath(repman.Conf.LogFile)
		mntLogger := log.New()
		mntLogger.SetLevel(log.InfoLevel)
		mntLogger.SetFormatter(&log.TextFormatter{DisableColors: true})
		mntHook, mntErr := s18log.NewRotateFileHook(s18log.RotateFileConfig{
			Filename:   mntLogFile,
			MaxSize:    repman.Conf.LogRotateMaxSize,
			MaxBackups: repman.Conf.LogRotateMaxBackup,
			MaxAge:     repman.Conf.LogRotateMaxAge,
			Level:      log.InfoLevel,
			Formatter: &log.TextFormatter{
				DisableColors:   true,
				TimestampFormat: "2006-01-02 15:04:05",
				FullTimestamp:   true,
			},
		})
		if mntErr != nil {
			repman.Logrus.WithError(mntErr).Warn("Can't init maintenance log file, maintenance events will only appear in main log")
		} else {
			mntLogger.AddHook(mntHook)
			repman.MaintenanceLogrus = mntLogger
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Maintenance log to file: %s", mntLogFile)
		}
	} else {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "No log file defined. Writing logs to stdout. Use journalctl to view logs.")
	}

	if !repman.Conf.Daemon {
		err := termbox.Init()
		if err != nil {
			repman.Logrus.WithError(err).Fatal("Termbox initialization error")
		}
	}
	repman.termlength = 40
	repman.Logrus.WithField("version", repman.Version).Info("Replication-Manager started in daemon mode")
	if installProfile.ProfileSource == "default" {
		// Neither the environment nor the program name chose: a renamed binary gets the pro
		// defaults and the embedded layout, say it so an operator can set REPLICATION_MANAGER_INSTALL_PROFILE.
		repman.Logrus.WithField("version", repman.Version).Warnf("Install profile %s, layout %s: chosen by default (program name %q names no flavour); set %s / %s to choose", installProfile.Profile, installProfile.Layout, filepath.Base(os.Args[0]), EnvInstallProfile, EnvInstallLayout)
	} else {
		repman.Logrus.WithField("version", repman.Version).Infof("Install profile %s (%s), layout %s (%s)", installProfile.Profile, installProfile.ProfileSource, installProfile.Layout, installProfile.LayoutSource)
	}
	loglen := repman.termlength - 9 - (len(strings.Split(repman.Conf.Hosts, ",")) * 3)
	repman.tlog = s18log.NewTermLog(loglen)
	repman.Logs = s18log.NewHttpLog(200)
	repman.GlobalLogs = s18log.NewHttpLog(200)
	repman.SecurityLogs = newInstanceLogRing(repman.Conf.LogSecurityLength, DefaultSecurityLogLength)
	repman.APIAccessLogs = newInstanceLogRing(repman.Conf.LogAPIAccessLength, DefaultAPIAccessLogLength)
	repman.Terms = make([]byte, 0)
	repman.TermsDT = time.Now()
	repman.InitServicePlans()
	repman.ServiceOrchestrators = repman.Conf.GetOrchestratorsProv()
	repman.DefaultOrchestrator = repman.defaultOrchestrator()
	repman.InitGrants()
	repman.InitRoles()
	repman.ReloadTerms()
	repman.InitSharedAppTemplates()
	repman.MonitorType = config.GetMonitorType()
	// ServiceRepos (the docker image tag list the GUI reads via json:"serviceRepos")
	// is loaded through ReloadServiceRepos so the exact same path is reused when the
	// back office pushes a fresh plugins/data/repos.json after startup (issue #1702).
	repman.ReloadServiceRepos()
	repman.ServiceTarballs, err = repman.Conf.GetTarballs(repman.Conf.Test)
	if err != nil {
		repman.Logrus.WithError(err).Errorf("Initialization tarballs repo failed: %s %s", repman.Conf.ShareDir+"/repo/tarballs.json", err)
	}

	repman.ServiceVM = config.GetVMType()
	repman.ServiceFS = config.GetFSType()
	repman.ServiceDisk = config.GetDiskType()
	repman.ServicePool = config.GetPoolType()
	repman.ServiceSSLMode = config.GetSSLMode()
	repman.BackupLogicalList = config.GetBackupLogicalType()
	repman.BackupPhysicalList = config.GetBackupPhysicalType()
	repman.BackupBinlogList = config.GetBackupBinlogType()
	repman.BinlogParseList = config.GetBinlogParseMode()
	repman.GraphiteTemplateList = repman.Conf.GetGraphiteTemplateList()

	if repman.Conf.OrchestratorTypeOf(repman.Conf.ProvOrchestrator) == "opensvc" {
		repman.Agents = []opensvc.Host{}
		repman.OpenSVC.Host, repman.OpenSVC.Port = misc.SplitHostPort(repman.Conf.ProvHost)
		repman.OpenSVC.User, repman.OpenSVC.Pass = misc.SplitPair(repman.Conf.ProvAdminUser)
		repman.OpenSVC.RplMgrUser, repman.OpenSVC.RplMgrPassword = misc.SplitPair(repman.Conf.ProvUser) //yaml licence
		repman.OpenSVC.RplMgrCodeApp = repman.Conf.ProvCodeApp
		if !repman.Conf.ProvOpensvcUseCollectorAPI {
			repman.OpenSVC.UseCollectorAPI = repman.Conf.ProvOpensvcUseCollectorAPI
			repman.OpenSVC.CertsDERSecret = repman.Conf.GetDecryptedValue("opensvc-p12-secret")
			err := repman.OpenSVC.LoadCert(repman.Conf.ProvOpensvcP12Certificate)
			if err != nil {
				repman.Logrus.Fatalf("Cannot load OpenSVC cluster certificate %s ", err)
			}
		}
		//don't Bootstrap opensvc to speedup test
		if repman.Conf.ProvRegister {
			err := repman.OpenSVC.Bootstrap(repman.Conf.ShareDir + "/opensvc/")
			if err != nil {
				repman.Logrus.Fatalf("%s", err)
			}
			repman.Logrus.Fatalf("Registration to %s collector done", repman.Conf.ProvHost)
		} else {
			repman.OpenSVC.User, repman.OpenSVC.Pass = misc.SplitPair(repman.Conf.ProvUser)
		}

	}

	// A FUSE mount left stuck by a replication-manager killed or crashed while it served it
	// keeps that process alive with the ports bound below (#2091): aborted before any bind.
	if aborted, err := s3fuse.AbortStuckMounts(repman.Conf.WorkingDir, 3*time.Second); err != nil {
		repman.Logrus.Errorf("%s", err)
	} else if len(aborted) > 0 {
		repman.Logrus.Warnf("Aborted the FUSE mount(s) a previous run left stuck: %s", strings.Join(aborted, ", "))
		time.Sleep(time.Second) // the stuck process ends and releases its ports
	}

	// Initialize go-carbon
	if repman.Conf.GraphiteEmbedded {
		graphite.User = ExpectedUser
		graphite.Log = repman.clog
		graphite.Log.AddHook(&writer.Hook{ // Send logs with level higher than warning to stderr
			Writer: os.Stderr,
			LogLevels: []log.Level{
				log.PanicLevel,
				log.FatalLevel,
				log.ErrorLevel,
				log.WarnLevel,
			},
		})

		go graphite.RunCarbon(repman.Conf)
		repman.Logrus.WithFields(log.Fields{
			"metricport": repman.Conf.GraphiteCarbonPort,
			"httpport":   repman.Conf.GraphiteCarbonServerPort,
		}).Info("Carbon server started")
		time.Sleep(2 * time.Second)

		graphite.LogApi = repman.cApiLog

		carbonApiLog := &lumberjack.Logger{
			Filename:   repman.Conf.WorkingDir + "/carbonapi.log", // Log file name
			MaxSize:    repman.Conf.LogRotateMaxSize,
			MaxBackups: repman.Conf.LogRotateMaxBackup,
			MaxAge:     repman.Conf.LogRotateMaxAge,
			Compress:   true, // Compress rotated log files
		}
		// Set Logrus to write only to the log file
		graphite.LogApi.SetOutput(carbonApiLog)

		// Optional: Configure log level and formatter
		graphite.LogApi.SetLevel(config.ToLogrusLevel(repman.Conf.LogGraphiteLevel))
		graphite.LogApi.SetFormatter(&logrus.TextFormatter{
			DisableColors:   true,
			TimestampFormat: "2006-01-02 15:04:05",
			FullTimestamp:   true,
		})

		// Set up a daily job to check and rotate the log file at midnight
		repman.globalScheduler.AddFunc("@daily", func() {
			repman.CheckAndRotateLog(carbonApiLog, ExpectedUser)
		})

		go graphite.RunCarbonApi(repman.Conf)
		repman.Logrus.WithField("apiport", repman.Conf.GraphiteCarbonApiPort).Info("Carbon server API started")
	}

	//repman.InitRestic()
	repman.Logrus.Infof("repman.Conf.WorkingDir : %s", repman.Conf.WorkingDir)
	repman.Logrus.Infof("repman.Conf.ShareDir : %s", repman.Conf.ShareDir)

	repman.initKeys()
	repman.ensureLoginUpgradeInfra()
	// output files of the decrypt command of older releases: removed, each named in the security log
	removed, errs := config.RemoveRevealFiles(config.RevealOutputDir)
	for _, f := range removed {
		repman.logSecurityEvent("reveal_file_removed", "", "", "Removed "+f+", an output file of the decrypt command of an older release")
	}
	for _, err := range errs {
		repman.logSecurityEvent("reveal_file_not_removed", "", "", "An output file of the decrypt command could not be removed: "+err.Error())
	}
	// the Cloud18 logins of the previous run: their sessions can be resumed (#2341)
	if n, err := repman.Conf.LoadCloud18Logins(); err != nil {
		repman.Logrus.Warnf("Cloud18 logins of the previous run not read: %s", err)
	} else if n > 0 {
		repman.Logrus.Infof("Cloud18 logins of the previous run kept: %d", n)
	}

	//	repman.currentCluster.SetCfgGroupDisplay(strClusters)
	if repman.Conf.MCPServ {
		repman.startMCPServer()
	}

	if repman.Conf.ApiServ {
		go repman.apiserver()
	} else {
		// No need to wait for API listener to limit privilege
		repman.IsApiListenerReady = true
	}
	// HTTP server should start after Cluster Init or may lead to various nil pointer if clients still requesting
	if repman.Conf.HttpServ {
		go repman.httpserver()
	} else {
		// No need to wait for API listener to limit privilege
		repman.IsHttpListenerReady = true
	}

	repman.globalScheduler.Start()

	repman.LimitPrivileges()

	// Phase 1: initialise every cluster without starting monitoring goroutines.
	for _, gl := range repman.ClusterList {
		repman.initCluster(gl)
	}

	// Phase 2: wire cross-cluster state now that all clusters are initialised.
	for _, cluster := range repman.Clusters {
		cluster.SetClusterList(repman.Clusters)
		cluster.SetClusterOrder(repman.ClusterList)
		cluster.SetDeprecatedKeys(repman.DeprecatedKeys)
		cluster.SetCarbonLogger(repman.clog)
	}

	// Phase 2b: the upgrade to the orchestrator entries (#2657), before any cluster runs:
	// idempotent, a no-op once applied
	repman.runOrchestratorMigration()

	// Phase 3: gateway conflict detection.
	// Both intra- and cross-cluster conflicts are cached in GatewayConflicts so
	// that APPERR005 fires, route ownership is accurate, and stale gateway
	// fragments are withdrawn.  Conflicts never prevent cluster start, monitoring,
	// or replication; the hard publish blocks live in OpenSVCProvisionRoute and the
	// API reject path.

	// 3a: intra-cluster — cache so APPERR005 fires for same-cluster route collisions.
	for _, gl := range repman.ClusterList {
		cl, ok := repman.Clusters[gl]
		if !ok {
			continue
		}
		if conflicts, _ := cl.DetectIntraClusterGatewayConflicts(); len(conflicts) > 0 {
			cl.MarkGatewayConflicts(conflicts)
			cl.WithdrawConflictedGatewayRoutes()
		}
	}

	// 3b: cross-cluster — cache conflicts and withdraw stale fragments, same as 3a.
	// Detection runs in ClusterList order so each cluster sees only routes from
	// earlier (higher-priority) clusters.  After marking, OwnGatewayRoutes excludes
	// the newly-conflicted apps so later clusters are not blocked by routes that
	// cannot actually be published.
	priorRoutesByGateway := make(map[string][][]config.Route)
	for _, gl := range repman.ClusterList {
		cl, ok := repman.Clusters[gl]
		if !ok {
			continue
		}
		gws := cl.Conf.GatewayServicesLower() // #1873: a cluster may sit on several gateways
		var prior [][]config.Route
		for _, gw := range gws {
			prior = append(prior, priorRoutesByGateway[gw]...)
		}
		if conflicts, _ := cl.DetectCrossClusterGatewayConflicts(prior); len(conflicts) > 0 {
			cl.MarkGatewayConflicts(conflicts)
			cl.WithdrawConflictedGatewayRoutes()
		}
		// OwnGatewayRoutes now excludes apps marked conflicted in either 3a or 3b,
		// so only genuinely publishable routes accumulate in the prior-routes pile.
		for _, gw := range gws {
			priorRoutesByGateway[gw] = append(priorRoutesByGateway[gw], cl.OwnGatewayRoutes(gw)...)
		}
	}

	// Ensure per-cluster plugin dirs are symlinks to the shared dir so that
	// locally built plugins are picked up immediately (not only after pull).
	repman.ensurePluginSymlinksAtStartup()

	// Phase 4: start monitoring goroutines after all validation is complete.
	for _, gl := range repman.ClusterList {
		if cl, ok := repman.Clusters[gl]; ok {
			go cl.Run()
		}
	}
	// The HTTP listener is up since before phase 1, so a login arriving during the phases found
	// no cluster (no ACL users yet) and was refused as "invalid credentials": three of those
	// from the standby peer reconnecting one second after the listener opened locked the admin
	// account for every client, dashboard included (preprod 2026-09-29, 11:39 and 11:55 UTC).
	// The ACL users load in phase 1 (initCluster); the flag is raised once every cluster is
	// initialised (phases 1-4 done). Before, loginHandler answers 503 "starting".
	repman.clustersReady.Store(true)
	// the server credential stores' worker waited for the clusters (startServerKvWorker):
	// what was queued meanwhile is written now, not at the next tick
	repman.startServerKvWorker()

	// Send initial email
	repman.SendClustersInitMail()

	repman.ReadCloud18Config()

	//this ticker make pull to github and check if there are new cluster pull
	ticker_GitPull := time.NewTicker(time.Duration(repman.Conf.GitMonitoringTicker) * time.Second)
	quit_GitPull := make(chan struct{})
	go func() {
		for {
			select {
			case <-ticker_GitPull.C:

			case <-quit_GitPull:
				ticker_GitPull.Stop()
				return
			}
		}
	}()

	//this ticker generate a new app access token, using app refresh token
	//then it generate a new PAT gitlab to preserved a valid PAT in order to clone/push/pull on the distant gitlab
	// GWU (#1872): poll the gateways' HAProxy stats for the egress of every cluster.
	go repman.gatewayTrafficLoop()
	// resource-manager-discovered-*: the agents' capacity into the config, on its own interval.
	go repman.discoveredResourcesLoop()

	// App API tokens (#2158) are renewed at provision: warn daily about those close to expiry.
	go func() {
		ticker := time.NewTicker(86400 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			for _, cluster := range repman.Clusters {
				cluster.WarnAppAPITokenExpiry()
			}
		}
	}()

	go repman.cloud18TokenRenewals()

	//	ticker := time.NewTicker(interval * time.Duration(repman.Conf.MonitoringTicker))
	repman.isStarted = true
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	clustersDone := make(chan struct{})
	go func() {
		s := <-sigs
		repman.Logrus.Printf("RECEIVED SIGNAL: %s", s)

		// Stop the main loop immediately so it stops queuing new git pushes,
		// config saves, and other periodic work before clusters finish stopping.
		// Without this, the main loop can keep enqueuing git push tasks while
		// processClusterQueue is blocked waiting for gitMutex — compounding the delay.
		repman.exit.Store(true)

		shutStart := time.Now()

		repman.Logrus.Info("Shutdown: stopping ticker goroutines")
		close(quit_GitPull)

		repman.Logrus.Infof("Shutdown: stopping %d clusters", len(repman.Clusters))
		clStart := time.Now()
		stopwg := sync.WaitGroup{}
		for _, cl := range repman.Clusters {
			stopwg.Add(1)
			go func(c *cluster.Cluster) {
				defer stopwg.Done()
				t := time.Now()
				c.Stop()
				repman.Logrus.Infof("Shutdown: cluster %s stopped in %s", c.Name, time.Since(t))
			}(cl)
		}
		stopwg.Wait()
		repman.Logrus.Infof("Shutdown: all clusters stopped in %s (total since signal %s)", time.Since(clStart), time.Since(shutStart))
		close(clustersDone)
	}()

	repman.RefreshDiskStats()

	var counter int64 = 0
	for !repman.exit.Load() {
		// Liveness signal for the GUI: a frozen loop cannot report itself
		// through states, so the dashboard watches this tick advance instead.
		repman.LoopTick = counter
		// before the heartbeat, whether arbitration is on or not: an unlock read at start, recorded
		// once arbitration is on with an eligible plan (T34, #2529)
		if cfgGroup != "arbitrator" {
			repman.trackArbitrationUnlock()
		}
		if repman.Conf.Arbitration {
			repman.Heartbeat()
		}
		time.Sleep(time.Second * time.Duration(repman.Conf.MonitoringTicker))

		if counter%60 == 0 {
			// The config-sync gate: one guarded goroutine, off the main loop, is
			// the single writer of config. It replaces the per-cluster save queue
			// AND the cluster-loop save (doc/implementation/config/CONFIG_SYNC.md).
			// The main loop must never block on git/disk I/O (go-git has no
			// timeout — a hung pull used to freeze every state producer), so the
			// whole cycle runs in the goroutine; if a prior cycle is still busy we
			// skip and surface GWARN013 instead of killing it.
			//
			// Only the Active server runs the gate: it is the single git writer
			// (two pushers race the shallow clone into "object not found"), and the
			// Standby has no authoritative config to persist — it converges by
			// pull/replay (below). Save is active-gated to match the standby's
			// no-local-save behavior (commit a3ad4855d).
			//
			// Inside the gate, in order (single writer, so no locks needed):
			//   1. SAVE: each active cluster's SaveCallBack (config .toml + runtime
			//      json incl. agents.json for the BO + peer event log), then the
			//      global config. Runs every cycle so the agents feed stays fresh.
			//   2. PUSH: dirty-gated — a real config change (IsNeedGitPush, set by
			//      SaveCallBack in step 1) or safetyDue (GitMonitoringTicker, the
			//      periodic feed/safety cadence). Config no longer waits on the
			//      timer; the agents.json staging throttle is unchanged.
			if repman.Status == ConstMonitorActif {
				repman.configSyncGate(counter%int64(repman.Conf.GitMonitoringTicker) == 0, true)
			}

			if repman.Conf.Cloud18 && repman.Conf.GitUrlPull != "" {
				if repman.cloud18PullBusy.CompareAndSwap(false, true) {
					go func() {
						defer repman.cloud18PullBusy.Store(false)
						repman.PullCloud18Configs()
						repman.ReloadTerms()
					}()
				} else {
					repman.SetState("GWARN013@cloud18pull", state.State{ErrType: "WARNING", ErrKey: "GWARN013", ErrDesc: fmt.Sprintf(config.GlobalError["GWARN013"], "cloud18 pull-repo sync"), ErrFrom: "REPMAN"})
				}
			}

			if repman.Conf.Cloud18 && !repman.Conf.Cloud18DisablePeers {
				// dispatchPeerHealthPoll self-guards on peerHealthBusy and runs the
				// poll + UpdateLocalPeer in its own goroutine, holding the flag for the
				// whole poll. A false return means a prior poll is still running (didn't
				// finish within this cycle) — surface the slow/stuck-poll warning.
				if !repman.dispatchPeerHealthPoll() {
					repman.SetState("GWARN013@peerhealth", state.State{ErrType: "WARNING", ErrKey: "GWARN013", ErrDesc: fmt.Sprintf(config.GlobalError["GWARN013"], "peer health poll"), ErrFrom: "REPMAN"})
				}
			}

			go repman.ReloadOpenSVCStats()
		}

		// at most every 5 ticks: a cycle that does not complete a waiter's save (a save error)
		// is retried at that pace until the waiter gives up, never on every tick
		if counter%60 != 0 && counter%5 == 0 && repman.Status == ConstMonitorActif && repman.clusterWaitsConfigSave() {
			repman.configSyncGate(false, false)
		}

		if counter%60 == 0 {
			repman.applyWebhookPolicy() // follows a Cloud18 connection made or ended
		}

		if counter%300 == 0 {
			go repman.GetAppTemplates()
			repman.RefreshDiskStats()
		}

		repman.ProduceClusterHeartbeatSupervisionStates()
		repman.ProduceGitSupervisionStates()
		repman.ProduceClusterAggregateStates()
		repman.ProduceContractedCapacityState()
		repman.ProduceLicensePullState()
		repman.ProducePluginKeyStates()
		repman.ProduceNewsState()
		repman.ProduceLicenceState()
		repman.ProduceAssistantStates()
		repman.ProduceEncryptionStates()
		repman.ProduceRetiredSettingStates()
		if counter%60 == 0 {
			repman.ProduceCloud18ConnectivityStates()
		} else {
			// The connectivity probes only run every %60 ticks while the
			// lifecycle clears every tick: carry their states across the
			// skipped ticks so they do not flap open/resolved.
			repman.PreserveState(gitlabConnectWarnErrKey, meetConnectWarnErrKey)
		}
		// Busy-overrun states are asserted only at their tick boundaries:
		// keep them open while the corresponding task is still running.
		if repman.gitSyncBusy.Load() {
			repman.PreserveState("GWARN013@gitsync")
		}
		if repman.cloud18PullBusy.Load() {
			repman.PreserveState("GWARN013@cloud18pull")
		}
		if repman.peerHealthBusy.Load() {
			repman.PreserveState("GWARN013@peerhealth")
		}
		repman.checkServerSecretKvStores()
		repman.ProcessAlertStateLifecycle()

		counter++
	}
	// Block until all cluster.Stop() goroutines finish so no config saves are lost.
	// The timeout guards against a hang if repman.exit is ever set outside the signal
	// handler (which would exit the loop without closing clustersDone).
	select {
	case <-clustersDone:
	case <-time.After(30 * time.Second):
		repman.Logrus.Warn("timed out waiting for clusters to stop")
	}

	if repman.exitMsg != "" {
		repman.Logrus.Println(repman.exitMsg)
	}
	if repman.CpuProfile != "" {
		pprof.StopCPUProfile()
	}
	repman.Stop()
	os.Exit(0)
	return nil

}

// ReloadServiceRepos reloads the server-level ServiceRepos -- the docker image
// tag list the GUI reads via json:"serviceRepos" (monitor.serviceRepos). It is
// sourced from GetDockerRepos, which prefers the back-office-pushed
// plugins/data/repos.json over the embedded fallback. It MUST be called whenever
// the -pull repo delivers a fresh repos.json; otherwise the GUI keeps showing the
// tag list captured at startup, while newer tags only land in the per-cluster
// DockerRepos (which is json:"-" and never serialized to the GUI). See issue #1702.
func (repman *ReplicationManager) ReloadServiceRepos() {
	repos, err := repman.Conf.GetDockerRepos(repman.Conf.ShareDir+"/repo/repos.json", repman.Conf.Test)
	if err != nil {
		repman.Logrus.WithError(err).Errorf("Reload docker repos failed: %s %s", repman.Conf.ShareDir+"/repo/repos.json", err)
		return
	}
	if len(repos) == 0 {
		return
	}
	if len(repos) != len(repman.ServiceRepos) {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
			"Service docker image repos updated: %d repos loaded from back office plugins/data/repos.json", len(repos))
	}
	repman.ServiceRepos = repos
}

// loadMainConfigInto reads the server's main config.toml into v, using the
// same resolution rules InitConfig applies at startup (~line 1622): an
// explicit --config file if set, otherwise search /etc/replication-manager/
// (or ConfDirExtra when embedded), ".", and the tarball path. Kept minimal
// and side-effect-free (no cluster discovery, no repman mutation) so callers
// like ReconstructLiveClusterConfig can reuse it without pulling in
// InitConfig's global-rebuild behavior. If ConfigFile is unset, this must
// still find the file -- omitting the fallback search here is exactly what
// left dev2 without its [dev2] section on reload (isolated.Sub("dev2") came
// back nil, "Could not parse configuration group", "No hosts list specified").
func (repman *ReplicationManager) loadMainConfigInto(v *viper.Viper) error {
	if repman.Conf.ConfigFile != "" {
		if _, err := os.Stat(repman.Conf.ConfigFile); err != nil {
			return fmt.Errorf("no config file %s: %w", repman.Conf.ConfigFile, err)
		}
		v.SetConfigFile(repman.Conf.ConfigFile)
	} else {
		v.SetConfigName("config")
		if repman.Conf.WithEmbed == "OFF" {
			v.AddConfigPath("/etc/replication-manager/")
		} else {
			v.AddConfigPath(repman.Conf.ConfDirExtra)
		}
		v.AddConfigPath(".")
		if repman.Conf.WithTarball == "ON" {
			v.AddConfigPath("/usr/local/replication-manager/etc")
		}
	}

	if err := v.ReadInConfig(); err != nil {
		var configNotFound viper.ConfigFileNotFoundError
		if errors.As(err, &configNotFound) {
			return nil
		}
		return fmt.Errorf("cannot parse config file: %w", err)
	}
	return nil
}

// ReconstructLiveClusterConfig rebuilds clusterName's config for a single
// already-running cluster, scoped to that cluster only. It deliberately does
// NOT go through InitConfig: InitConfig rediscovers the whole cluster list,
// rebuilds repman.ClusterList/ImmutableClusterList/ImmuableFlagMaps/
// DynamicFlagMaps for every cluster, and -- critically -- recomputes
// WorkingDir from scratch. Its non-root fallback (hasExplicitWorkingDir,
// see ~line 1897) silently relocates WorkingDir to
// ~/.local/replication-manager/data the moment it can't re-derive the
// original startup context, which on a live reload quietly moved an
// already-running cluster's data directory out from under it (HAProxy,
// restic and the job-script deployer all went looking in the new, empty
// directory and treated it as first boot -- see logs/reload-config.log).
//
// Anchoring baseConf on the live *repman.Conf (as reconstructImportedClusterConfig
// does for freshly-imported clusters) sidesteps that entirely: WorkingDir,
// ShareDir, BaseDir etc. keep whatever value startup already resolved unless
// the cluster's own TOML section explicitly overrides them.
func (repman *ReplicationManager) ReconstructLiveClusterConfig(clusterName string) (config.Config, error) {
	isolated := viper.New()
	isolated.SetConfigType("toml")

	if err := repman.loadMainConfigInto(isolated); err != nil {
		return config.Config{}, err
	}

	// Global saved-default overlay (dynamic [DEFAULT]-scope settings changed
	// since the last restart, persisted to WorkingDir/default.toml) -- feeds
	// the [saved-default] layering below, same as InitConfig's
	// monitoringSaveConfig block (~line 1800).
	defaultTomlPath := filepath.Join(repman.Conf.WorkingDir, "default.toml")
	if _, err := os.Stat(defaultTomlPath); err == nil {
		isolated.SetConfigFile(defaultTomlPath)
		if err := isolated.MergeInConfig(); err != nil {
			return config.Config{}, fmt.Errorf("cannot parse %s: %w", defaultTomlPath, err)
		}
	}

	// Optional include directory (default.include), same as InitConfig: a
	// cluster's static section can live there instead of the main file.
	// A missing include dir is expected (InitConfig treats it the same way,
	// just at Debug level) but any other read failure -- permissions, an
	// unmounted path -- must be visible: silently continuing here would
	// reload the cluster with its static section quietly dropped, exactly
	// the "No hosts list specified" failure this function exists to avoid.
	if includeDir := isolated.GetString("default.include"); includeDir != "" {
		files, err := os.ReadDir(includeDir)
		if err != nil {
			if !os.IsNotExist(err) {
				repman.Logrus.WithError(err).Warnf("ReconstructLiveClusterConfig(%s): cannot read include dir %s", clusterName, includeDir)
			}
		} else {
			for _, f := range files {
				if f.IsDir() || !strings.HasSuffix(f.Name(), ".toml") {
					continue
				}
				isolated.SetConfigName(f.Name())
				isolated.SetConfigFile(filepath.Join(includeDir, f.Name()))
				if err := isolated.MergeInConfig(); err != nil {
					return config.Config{}, fmt.Errorf("cannot parse include file %s: %w", f.Name(), err)
				}
			}
		}
	}

	// Saved cluster overlay (dynamic settings persisted since the last
	// restart) -- mirrors InitConfig's per-cluster "Parsing saved config
	// from working directory" merge, but only for this one cluster.
	clusterTomlPath := filepath.Join(repman.Conf.WorkingDir, clusterName, clusterName+".toml")
	if _, err := os.Stat(clusterTomlPath); err == nil {
		isolated.SetConfigName(clusterName)
		isolated.SetConfigFile(clusterTomlPath)
		if err := isolated.MergeInConfig(); err != nil {
			return config.Config{}, fmt.Errorf("cannot parse %s: %w", clusterTomlPath, err)
		}
	}

	repman.Lock()
	defaultImmuable := repman.ImmuableFlagMaps["default"]
	defaultDynamic := repman.DynamicFlagMaps["default"]
	repman.Unlock()

	// Re-layer [DEFAULT]/[saved-default] from disk on top of the live
	// baseline: a reload should reflect default-section edits made since
	// startup (matching InitConfig's own default-then-cluster layering, see
	// ~line 1875), not just re-apply the cluster's own section. Unmarshal
	// only overwrites fields actually present in the TOML, so anything not
	// explicitly set on disk -- WorkingDir, ShareDir, Interactive (toml:"-")
	// -- still falls through to the live baseConf value untouched.
	baseConf := *repman.Conf
	if cf1 := isolated.Sub("default"); cf1 != nil {
		repman.initAlias(cf1)
		cf1.Unmarshal(&baseConf)
	}
	if cf3 := isolated.Sub("saved-default"); cf3 != nil {
		for _, f := range cf3.AllKeys() {
			if v, ok := repman.Conf.GetImmuableFlag(f); ok {
				cf3.Set(f, v)
			}
		}
		repman.initAlias(cf3)
		cf3.Unmarshal(&baseConf)
	}

	return repman.GetClusterConfig(isolated, defaultImmuable, defaultDynamic, clusterName, baseConf), nil
}

// ReloadLiveClusterConfig reconstructs clusterName's config in isolation (see
// ReconstructLiveClusterConfig) and applies it to the running mycluster.
// Callers driving a single-cluster settings reload should use this instead of
// InitConfig+ReloadClusterConfig, which mutates global server state as a side
// effect of reloading one cluster.
func (repman *ReplicationManager) ReloadLiveClusterConfig(mycluster *cluster.Cluster, clusterName string) error {
	if err := repman.flushPendingClusterSave(mycluster); err != nil {
		return err
	}
	conf, err := repman.ReconstructLiveClusterConfig(clusterName)
	if err != nil {
		return err
	}
	repman.Lock()
	repman.Confs[clusterName] = conf
	repman.Unlock()
	repman.ReloadClusterConfig(mycluster, clusterName)
	return nil
}

// flushPendingClusterSave writes a change the config-sync gate has not saved yet before a reload
// reads the cluster's file back: a reload right after a setting or a server add rebuilt the
// cluster from the file without them (the change lost, its services left provisioned). It asks
// the gate (WaitConfigSaved, T25: the gate stays the only writer) and refuses the reload when
// the save does not complete. Only the active repman runs the gate: a standby has no local save
// to flush.
func (repman *ReplicationManager) flushPendingClusterSave(mycluster *cluster.Cluster) error {
	if mycluster == nil || !mycluster.IsNeedConfigSave || repman.Status != ConstMonitorActif {
		return nil
	}
	if err := mycluster.WaitConfigSaved(); err != nil {
		return fmt.Errorf("reload refused: the pending configuration change of %s is not saved yet (%w); retry", mycluster.Name, err)
	}
	return nil
}

// deriveClusterConfFields applies the runtime-computed fields that never come
// from TOML/env/flags (Interactive has toml:"-" and is derived purely from
// FailMode) or need resolving against the running host (localhost
// MonitorAddress, BaseDir-relative ShareDir/WorkingDir). initCluster applies
// these at startup; ReloadClusterConfig must reapply them on every reload or
// they silently reset to their zero values -- e.g. Interactive resets to
// false, forcing automatic failover even when fail-mode=manual.
func (repman *ReplicationManager) deriveClusterConfFields(conf *config.Config) {
	if conf.MonitorAddress == "localhost" {
		conf.MonitorAddress = repman.resolveHostIp()
	}
	conf.Interactive = conf.FailMode == "manual"
	if conf.BaseDir != "system" {
		conf.ShareDir = conf.BaseDir + "/share"
		conf.WorkingDir = conf.BaseDir + "/data"
	}
}

// ReloadClusterConfig applies clusterName's config after repman.InitConfig,
// re-pointing ImmuableFlagMap/DynamicFlagMap/DefaultFlagMap at the per-cluster
// maps the way initCluster does at startup -- InitConfig itself leaves them on
// the global-default maps, which breaks secret decryption. Callers should use
// this instead of cluster.ReloadConfig directly.
func (repman *ReplicationManager) ReloadClusterConfig(mycluster *cluster.Cluster, clusterName string) {
	// repman.Confs/ImmuableFlagMaps/DynamicFlagMaps are plain maps read and
	// written from concurrent HTTP/gRPC reload requests (possibly for
	// different clusters at once) -- lock around every access to them here,
	// but release before the potentially slow mycluster.ReloadConfig(conf)
	// call below so a single cluster's reload doesn't hold the server-wide
	// lock for the duration of its topology discovery.
	repman.Lock()
	conf := repman.Confs[clusterName]
	conf.ImmuableFlagMap = repman.ImmuableFlagMaps[clusterName]
	conf.DynamicFlagMap = repman.DynamicFlagMaps[clusterName]
	conf.DefaultFlagMap = repman.DefaultFlagMap
	repman.deriveClusterConfFields(&conf)
	repman.Confs[clusterName] = conf
	repman.Unlock()

	mycluster.ReloadConfig(conf)
}

// initCluster initialises a cluster and registers it in repman.Clusters but
// does NOT start its monitoring goroutine.  Call go cl.Run() (or StartCluster)
// separately.  The startup sequence uses initCluster so cross-cluster gateway
// validation can run before any goroutine is live.
func (repman *ReplicationManager) initCluster(clusterName string) (*cluster.Cluster, error) {
	repman.currentCluster = new(cluster.Cluster)
	repman.currentCluster.Logrus = repman.Logrus
	repman.currentCluster.SecurityLogrus = repman.SecurityLogrus
	repman.currentCluster.WorkloadLogrus = repman.WorkloadLogrus
	repman.currentCluster.SchemaLogrus = repman.SchemaLogrus
	repman.currentCluster.MaintenanceLogrus = repman.MaintenanceLogrus
	repman.currentCluster.Partner = &repman.Partner
	repman.currentCluster.ServerGlobals = repman.serverGlobals
	repman.currentCluster.ConfigManager = repman.ConfigManager

	repman.currentCluster.CreateTemplateMD5Channel()
	go repman.currentCluster.InitiateRefreshTemplateMD5Worker()

	myClusterConf := repman.Confs[clusterName]
	repman.deriveClusterConfFields(&myClusterConf)

	myClusterConf.ImmuableFlagMap = repman.ImmuableFlagMaps[clusterName]
	myClusterConf.DynamicFlagMap = repman.DynamicFlagMaps[clusterName]
	myClusterConf.DefaultFlagMap = repman.DefaultFlagMap
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Starting cluster: %s workingdir %s", clusterName, myClusterConf.WorkingDir)

	repman.VersionConfs[clusterName].ConfInit = myClusterConf

	// Use default key if cluster key is not found
	k, _ := repman.VersionConfs[clusterName].ConfInit.LoadEncrytionKey()
	if k == nil && repman.Conf.SecretKey != nil {
		repman.VersionConfs[clusterName].ConfInit.SecretKey = repman.Conf.SecretKey
		repman.VersionConfs[clusterName].ConfInit.MonitoringKeyPath = repman.Conf.MonitoringKeyPath
	}

	if myClusterConf.Measurement {
		repman.currentCluster.ErrorConfigs = config.ParseConfigMeasurement(&myClusterConf, repman.DefaultFlagMap, myClusterConf.MeasurementAutoClampLimit)
	}

	repman.currentCluster.OsUser = repman.OsUser
	repman.currentCluster.SessionManager = repman.SessionManager
	repman.currentCluster.DiskStatManager = repman.DiskStatManager
	repman.currentCluster.Mailer = repman.Mailer
	repman.currentCluster.Init(repman.VersionConfs[clusterName], clusterName, &repman.tlog, &repman.Logs, repman.termlength, repman.UUID, repman.Version, repman.Hostname)
	// Report the full git-describe version (nightly detection) and repman's own
	// process start time to the BO via clusterstate.json — RepMgrVersion stays the base tag.
	repman.currentCluster.RepMgrFullVersion = repman.Fullversion
	repman.currentCluster.RepMgrReleaseLine = ReleaseLine
	repman.currentCluster.RepMgrRestartTime = repman.StartTime.Unix()
	repman.Lock()
	repman.Clusters[clusterName] = repman.currentCluster
	repman.Unlock()
	repman.currentCluster.SetCertificate(repman.OpenSVC)
	// The ResourceManager is repman-side and infra-wide (Epic #1776): created once, shared
	// into every cluster. The per-server consumed reading then survives the cluster's
	// ServerMonitor recreations here (fixes the graph flapping), and it is where the
	// per-cluster / per-agent consumed views and capacity ("is there room?") live.
	if repman.resourceManager == nil {
		repman.resourceManager = cluster.NewResourceManager()
	}
	// Global policy: the share of the metal repman may allocate (protects non-repman
	// workloads). resource-manager-* family (repman-side / on-prem first-class, NOT cloud18).
	repman.resourceManager.SetQuotaPct(repman.Conf.ResourceManagerInfraQuotaPct)
	repman.resourceManager.SetSmtGain(repman.Conf.ResourceManagerSmtGain)
	repman.resourceManager.SetPrices(repman.billingPrices())
	// the catalogue read at start (LoadMarketplaceCatalogue) before the manager existed
	repman.resourceManager.SetMarketplaceCatalogue(repman.MarketplaceCatalogue())
	if repman.Conf.WorkingDir != "" {
		logf := func(format string, args ...interface{}) {
			if repman.Logrus != nil {
				repman.Logrus.WithFields(log.Fields{"module": "billing"}).Infof(format, args...)
			}
		}
		if err := repman.resourceManager.SetBillingDir(repman.Conf.WorkingDir, logf); err != nil {
			logf("%s: %v", cluster.UnitsLogName, err)
		}
		repman.resourceManager.SetFinalPush(repman.PushUnitsLogToGit)
	}
	if err := repman.resourceManager.ApplyRatioSettings(repman.Conf.ResourceManagerRatioDBU, repman.Conf.ResourceManagerRatioAPU, repman.Conf.ResourceManagerRatioBKU); err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "%s (built-in defaults kept for the profiles that failed)", err)
	}
	repman.currentCluster.SetResourceManager(repman.resourceManager)

	if repman.currentCluster.Conf.SecretKey == nil {
		repman.currentCluster.SetState("ERR00090", state.State{ErrType: "WARNING", ErrDesc: config.ClusterError["ERR00090"], ErrFrom: "CLUSTER"})
	}

	repman.AddLocalAdminUserACL(repman.currentCluster, false)

	// The registered Cloud18 account is the instance's owner: sysops and dbops on every
	// cluster at each start, like admin, whatever way it registered (realm or older), and
	// without a stored password (it signs in through Cloud18, cluster.IsCloud18Identity).
	if repman.Conf.Cloud18GitUser != "" && repman.Conf.Cloud18 {
		repman.AddCloud18GitUser(repman.currentCluster, false)
	}

	// Reload Users
	repman.currentCluster.LoadAPIUsers()
	repman.currentCluster.SaveAcls()
	// the marketplace's vault offers, on when the cluster has no other credential store on (#2227): here for
	// the clusters of the startup too, whose catalogue was read before they existed
	repman.currentCluster.EnsureMarketplaceVaults(repman.MarketplaceCatalogue().Vaults)
	repman.ConfigManager.UpdateLoggerConfig(clusterName, repman.currentCluster.Conf)
	repman.ConfigManager.SaveConfig(repman.currentCluster, true)

	return repman.currentCluster, nil
}

// StartCluster initialises a cluster and immediately starts its monitoring
// goroutine.  Used for dynamic cluster creation (API, git auto-discovery).
// The server startup sequence uses initCluster + go cl.Run() directly so that
// cross-cluster gateway validation can run before any goroutine is live.
func (repman *ReplicationManager) StartCluster(clusterName string) (*cluster.Cluster, error) {
	cl, err := repman.initCluster(clusterName)
	if err != nil {
		return nil, err
	}

	// Snapshot cluster map and order under the lock so Mirror phases 2 and 3b
	// don't race with concurrent StartCluster / DeleteCluster mutations.
	repman.Lock()
	clustersCopy := make(map[string]*cluster.Cluster, len(repman.Clusters))
	for k, v := range repman.Clusters {
		clustersCopy[k] = v
	}
	clusterOrderCopy := make([]string, len(repman.ClusterList))
	copy(clusterOrderCopy, repman.ClusterList)
	repman.Unlock()

	// Mirror Phase 2: wire cross-cluster state so the new cluster can see peers.
	cl.SetClusterList(clustersCopy)
	cl.SetClusterOrder(clusterOrderCopy)
	cl.SetDeprecatedKeys(repman.DeprecatedKeys)
	cl.SetCarbonLogger(repman.clog)

	// Mirror Phase 3a: refresh intra-cluster conflict cache.
	cl.RefreshGatewayConflicts()
	cl.WithdrawConflictedGatewayRoutes()

	// Mirror Phase 3b: cache cross-cluster conflicts and withdraw stale fragments —
	// same policy as full startup and ReloadConfig.  Applies to git auto-discovery
	// and dynamic API adds so that APPERR005 fires, route ownership is accurate,
	// and previously published fragments for a losing cluster are cleaned up.
	if cl.Conf.PrimaryGatewayService() != "" {
		var priorRoutes [][]config.Route
		for _, name := range clusterOrderCopy {
			if name == clusterName {
				break
			}
			peer := clustersCopy[name]
			if peer == nil {
				continue
			}
			if peer.Conf.SharesGateway(cl.Conf) { // #1873
				priorRoutes = append(priorRoutes, peer.OwnGatewayRoutesAny()...)
			}
		}
		if conflicts, _ := cl.DetectCrossClusterGatewayConflicts(priorRoutes); len(conflicts) > 0 {
			cl.MarkGatewayConflicts(conflicts)
			cl.WithdrawConflictedGatewayRoutes()
		}
	}

	go cl.Run()
	return cl, nil
}

// refreshAllPeers propagates the current cluster map and priority order to
// every running cluster.  Must be called after any mutation of repman.Clusters
// or repman.ClusterList (dynamic API add, git auto-discovery) so that
// cross-cluster lookups stay consistent across all clusters, not just the
// newly started one.  It is intentionally separate from StartCluster() because
// callers control when the ClusterList append is done relative to the start —
// future StartCluster() callers must invoke this helper themselves after the
// list is fully updated.
func (repman *ReplicationManager) refreshAllPeers() {
	repman.Lock()
	clusterList := make([]string, len(repman.ClusterList))
	copy(clusterList, repman.ClusterList)
	clusters := make(map[string]*cluster.Cluster, len(repman.Clusters))
	for k, v := range repman.Clusters {
		clusters[k] = v
	}
	repman.Unlock()

	for _, cl := range clusters {
		cl.SetClusterList(clusters)
		cl.SetClusterOrder(clusterList)
	}
}

// recomputeConflictsForGateway performs a full intra- and cross-cluster gateway
// conflict recomputation for every cluster currently attached to gw.
// Phase 1 rebuilds each cluster's intra-cluster snapshot; Phase 2 runs
// cross-cluster detection in ClusterList priority order, marking conflicts and
// withdrawing stale fragments so that OwnGatewayRoutes stays accurate.
func (repman *ReplicationManager) recomputeConflictsForGateway(gw string) {
	if gw == "" {
		return
	}
	// Snapshot ClusterList order and Cluster pointers under the repman lock to
	// avoid racing with StartCluster / cluster removal which mutate both under
	// that same lock.  The cluster objects themselves are not removed while we
	// hold a pointer — only the map entry may disappear.
	repman.Lock()
	clusterOrder := make([]string, len(repman.ClusterList))
	copy(clusterOrder, repman.ClusterList)
	clusters := make(map[string]*cluster.Cluster, len(repman.Clusters))
	for k, v := range repman.Clusters {
		clusters[k] = v
	}
	repman.Unlock()

	// Phase 1: intra-cluster snapshots must be fresh before Phase 2 reads
	// OwnGatewayRoutes (which filters the GatewayConflicts map).
	for _, name := range clusterOrder {
		peer := clusters[name]
		if peer == nil || !peer.Conf.HasGateway(gw) {
			continue
		}
		peer.RefreshGatewayConflicts()
		peer.WithdrawConflictedGatewayRoutes()
	}
	// Phase 2: cross-cluster detection in priority order.
	var priorRoutes [][]config.Route
	for _, name := range clusterOrder {
		peer := clusters[name]
		if peer == nil || !peer.Conf.HasGateway(gw) {
			continue
		}
		if conflicts, _ := peer.DetectCrossClusterGatewayConflicts(priorRoutes); len(conflicts) > 0 {
			peer.MarkGatewayConflicts(conflicts)
			peer.WithdrawConflictedGatewayRoutes()
		}
		priorRoutes = append(priorRoutes, peer.OwnGatewayRoutes(gw)...)
	}
}

// RecomputeGatewayConflicts performs a full intra- and cross-cluster gateway
// conflict recomputation for every cluster that shares the same gateway as
// changedClusterName.  Call this after any route mutation (add / modify / drop)
// so that peer clusters' cached GatewayConflicts entries are kept accurate.
//
// prevGateway must be the Cloud18GatewayService value the cluster held BEFORE
// the change was applied.  When the gateway is unchanged pass "".  When it
// differs from the current value (e.g. after a config reload that moved the
// cluster from one gateway to another), this function also recomputes the old
// gateway's peers so they are no longer blocked by a cluster that has left.
//
// When changedClusterName has no current gateway, only its intra-cluster cache
// is refreshed (unless prevGateway is set, in which case old peers are cleared).
func (repman *ReplicationManager) RecomputeGatewayConflicts(changedClusterName, prevGateway string) {
	repman.Lock()
	changed := repman.Clusters[changedClusterName]
	repman.Unlock()
	if changed == nil {
		return
	}

	gws := changed.Conf.GatewayServicesLower() // #1873: every current gateway
	if len(gws) > 0 {
		for _, gw := range gws {
			repman.recomputeConflictsForGateway(gw)
		}
	} else {
		// No current gateway: local intra-cluster refresh only.
		changed.RefreshGatewayConflicts()
		changed.WithdrawConflictedGatewayRoutes()
	}

	// If the cluster left a gateway (moved, or left entirely), recompute that
	// gateway so peers that were blocked by this cluster are unblocked.
	for _, prev := range config.SplitGatewayList(strings.ToLower(prevGateway)) {
		if !changed.Conf.HasGateway(prev) {
			repman.recomputeConflictsForGateway(prev)
		}
	}
}

func (repman *ReplicationManager) HeartbeatPeerSplitBrain(peer string, bcksplitbrain bool) bool {
	timeout := time.Duration(time.Duration(repman.Conf.MonitoringTicker) * time.Second * 4)
	// No simulator short-circuit here: the peer cut only sleeps THIS node's
	// /api/heartbeat (the inbound direction). The outbound request below runs
	// for real and times out on its own against the peer's sleeping
	// /api/heartbeat — but only if the peer also has the cut armed. Each side
	// is injected independently, exactly like a real partition where both
	// servers fail to heartbeat each other.
	/*	Host, _ := misc.SplitHostPort(peer)
		ha, err := net.LookupHost(Host)
		if err != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlErr, "Resolv %s DNS err: %s", Host, err)
		} else {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlErr, "Resolv %s DNS say: %s", Host, ha[0])
		}
	*/

	// A peer written without a scheme is called over the scheme that last
	// answered (http first). On a scheme mismatch -- an https-only API answers
	// plain http with a 400, an http API answers https with a malformed
	// response -- the other scheme is tried once and kept for this peer, and
	// GWARN019 tells which value to write. An explicit scheme is never changed.
	explicit := strings.HasPrefix(peer, "https://") || strings.HasPrefix(peer, "http://")
	scheme := ""
	if !explicit {
		scheme = repman.peerHeartbeatScheme(peer)
	}
	url := scheme + peer + "/api/heartbeat"
	// the challenge the peer answers with its proof for the arbitration unlock (takePeerArbitrationUnlock)
	nonce := newHeartbeatNonce()
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlDbg, "Sending peer request to node %s", url)
	h, err := fetchPeerHeartbeat(url, nonce, timeout)
	if err != nil && !explicit && errors.Is(err, errPeerSchemeMismatch) {
		other := otherHeartbeatScheme(scheme)
		if h2, err2 := fetchPeerHeartbeat(other+peer+"/api/heartbeat", nonce, timeout); err2 == nil {
			repman.arbPeerScheme.Store(peer, other)
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlWarn, "Peer %s answers on %s only: set arbitration-peer-hosts to %s%s", peer, other, other, peer)
			h, err, url = h2, nil, other+peer+"/api/heartbeat"
		} else {
			// both schemes failed: keep the second one's error, which may be the
			// real cause (a certificate the system does not trust, for instance)
			err = fmt.Errorf("%w; over %s: %v", err, other, err2)
		}
	}
	if err != nil {
		reason := err.Error()
		if explicit && errors.Is(err, errPeerSchemeMismatch) {
			reason += " -- the peer API does not serve " + strings.SplitN(peer, "://", 2)[0] + ", fix the scheme in arbitration-peer-hosts"
		}
		if repman.peerHeartbeatFailures == nil {
			repman.peerHeartbeatFailures = make(map[string]string)
		}
		repman.peerHeartbeatFailures[peer] = url + ": " + reason
		if !bcksplitbrain {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlWarn, "Peer heartbeat %s failed: %s", url, reason)
		}
		return true
	}
	delete(repman.peerHeartbeatFailures, peer)
	repman.takePeerArbitrationUnlock(peer, h, nonce)
	if h.UID == repman.Conf.ArbitrationSasUniqueId {
		repman.peerHeartbeatSameUID = true
	}
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlDbg, "Peer heartbeat response: %v", h)
	repman.recordPeerAPIURL(peer, h)
	// CALM authority: the peer answered, so we can talk and are NOT split.
	// Resolve to the anti-peer status; the cluster reinforce loop in
	// Heartbeat() then pushes repman.Status down onto the clusters.
	//   - peer Active and we are Active  -> dual-active: yield to Standby
	//     (the peer keeps driving; failback is never automatic).
	//   - both Standby (e.g. a node just (re)joined after a restart) -> the
	//     main (lowest arbitration uid) claims Active; the higher-uid peer,
	//     seeing us Active next tick, stays Standby. This un-sticks the
	//     both-Standby startup case WITHOUT declaring a split brain.
	if h.Status == ConstMonitorActif && repman.Status == ConstMonitorActif {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlInfo, "Calm: peer is Active and so are we — yielding to Standby")
		repman.Status = ConstMonitorStandby
	} else if h.Status == ConstMonitorStandby && repman.Status == ConstMonitorStandby && repman.Conf.ArbitrationSasUniqueId < h.UID {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlInfo, "Calm: both Standby and we are the main (uid %d < peer %d) — claiming Active", repman.Conf.ArbitrationSasUniqueId, h.UID)
		repman.Status = ConstMonitorActif
	}
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlDbg, "No peer split brain, peer status is %s, my status is %s", h.Status, repman.Status)

	return false
}

// SimulateHeartbeatFailure severs the peer heartbeat (both directions) for the given
// duration to simulate this node being isolated from its peer.
func (repman *ReplicationManager) SimulateHeartbeatFailure(seconds int64) {
	if seconds <= 0 {
		seconds = 120
	}
	if seconds > 900 {
		seconds = 900
	}
	repman.sbHeartbeatFailUntil.Store(time.Now().Unix() + seconds)
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlWarn, "SPLITBRAIN SIMULATION: peer heartbeat severed for %ds", seconds)
}

// RestoreHeartbeat restores the peer heartbeat immediately.
func (repman *ReplicationManager) RestoreHeartbeat() {
	repman.sbHeartbeatFailUntil.Store(0)
}

// getClusterTestCredentials returns a local user (User/Password) that carries the
// cluster-test grant for the given cluster. Both repman share the same admin
// user/password, so these credentials authenticate on the peer as well.
func (repman *ReplicationManager) getClusterTestCredentials(clusterName string) (string, string, bool) {
	cl := repman.getClusterByName(clusterName)
	if cl == nil {
		return "", "", false
	}
	// PREFER "admin": cl.APIUsers is a map (random iteration order), and service
	// accounts like sysops-cloud18 (git-sync) also hold the cluster-test grant but
	// lock out after failed auth — so a random pick flaps the peer login between
	// working (admin) and 401 (locked service account). Deterministic admin
	// preference removes the flap.
	var fbUser, fbPass string
	for _, u := range cl.GetAPIUsers() {
		if u.Grants == nil || !u.Grants[config.GrantClusterTest] || u.Password == "" {
			continue
		}
		if u.User == "admin" {
			return u.User, u.Password, true
		}
		if fbUser == "" {
			fbUser, fbPass = u.User, u.Password
		}
	}
	if fbUser != "" {
		return fbUser, fbPass, true
	}
	return "", "", false
}

// peerSplitBrainLogin resolves the arbitration peer (ArbitrationPeerHosts),
// logs in with the shared admin credentials for clusterName, and returns the
// peer base URL and a bearer token.
func (repman *ReplicationManager) peerSplitBrainLogin(clusterName string) (base string, token string, err error) {
	if repman.Conf.ArbitrationPeerHosts == "" {
		return "", "", errors.New("no arbitration-peer-hosts configured")
	}
	peerHost := strings.TrimSpace(strings.Split(repman.Conf.ArbitrationPeerHosts, ",")[0])
	scheme := "http://"
	if strings.HasPrefix(peerHost, "http://") || strings.HasPrefix(peerHost, "https://") {
		scheme = ""
	}
	base = scheme + peerHost

	user, pass, ok := repman.getClusterTestCredentials(clusterName)
	if !ok {
		return "", "", errors.New("no local user with cluster-test grant to authenticate to peer")
	}
	loginBody, _ := json.Marshal(userCredentials{Username: user, Password: pass})
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Post(base+"/api/login", "application/json", bytes.NewBuffer(loginBody))
	if err != nil {
		return "", "", fmt.Errorf("peer login failed: %w", err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("peer login rejected (%d): %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	var tok AuthTokenWithUpgrade
	if err := json.Unmarshal(respBody, &tok); err != nil || tok.Token == "" {
		return "", "", fmt.Errorf("peer login returned no token: %s", strings.TrimSpace(string(respBody)))
	}
	return base, tok.Token, nil
}

// peerSplitBrainPost issues an authenticated POST to a split-brain-simulator
// endpoint on the peer. rawQuery may be empty (e.g. for restore).
func (repman *ReplicationManager) peerSplitBrainPost(base, token, clusterName, action, rawQuery string) error {
	url := fmt.Sprintf("%s/api/clusters/%s/test/split-brain-simulator/%s%s", base, clusterName, action, rawQuery)
	req, err := http.NewRequest("POST", url, nil)
	if err != nil {
		return fmt.Errorf("peer %s request build failed: %w", action, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("peer %s call failed: %w", action, err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("peer %s rejected (%d): %s", action, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// SimulatePeerSplitBrain is the REMOTE half of the minority-with-master
// orchestration: it logs in to the arbitration peer with the shared admin
// credentials and POSTs a split-brain-simulator endpoint for the given cluster.
// repman1 uses it to arm two independent cuts on repman2 (its inbound heartbeat,
// and its link to the master colocated on the minority side), so both nodes fail
// to heartbeat each other exactly like a real cable cut. action is
// "simulate-heartbeat-failure" or "simulate-master-failure". The cut is armed on
// the peer's own bounded, self-expiring timer — a crash of this orchestrator
// never strands the peer.
func (repman *ReplicationManager) SimulatePeerSplitBrain(clusterName, action string, seconds int64) error {
	base, token, err := repman.peerSplitBrainLogin(clusterName)
	if err != nil {
		return err
	}
	if err := repman.peerSplitBrainPost(base, token, clusterName, action, fmt.Sprintf("?duration=%d", seconds)); err != nil {
		return err
	}
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlInfo, "SPLITBRAIN SIMULATION: armed %s on peer for cluster %s", action, clusterName)
	return nil
}

// SimulatePeerRestore clears every simulated cut on the peer immediately (rather
// than waiting for the peer's own bounded auto-restore), so the remote side is
// cleaned up symmetrically with the local side on the happy path. This is only
// an optimization: crash safety already comes from the peer's own timer.
func (repman *ReplicationManager) SimulatePeerRestore(clusterName string) error {
	base, token, err := repman.peerSplitBrainLogin(clusterName)
	if err != nil {
		return err
	}
	if err := repman.peerSplitBrainPost(base, token, clusterName, "restore", ""); err != nil {
		return err
	}
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlInfo, "SPLITBRAIN SIMULATION: cleared all cuts on peer for cluster %s", clusterName)
	return nil
}

// PeerIsActive reports whether the arbitration peer (repman2) is currently
// Active for clusterName. It logs in to the peer with the shared cluster-test
// credentials and reads the cluster's activePassiveStatus. The dual-active
// regtest needs this because a node cannot observe a two-actives condition from
// its own status alone.
func (repman *ReplicationManager) PeerIsActive(clusterName string) (bool, error) {
	status, err := repman.peerClusterStatus(clusterName)
	if err != nil {
		return false, err
	}
	return status.ActivePassiveStatus == "A", nil
}

// peerClusterView is the part of the peer's cluster status the regtest reads.
type peerClusterView struct {
	ActivePassiveStatus string `json:"activePassiveStatus"`
	Config              struct {
		FailMode string `json:"failoverMode"`
	} `json:"config"`
	// FailoverHistory: the peer's failovers and switchovers of the cluster, oldest first (#2538)
	FailoverHistory []struct {
		URL              string
		ElectedMasterURL string
		UnixTimestamp    int64
	} `json:"failoverHistory"`
}

// PeerLastElection returns the last failover or switchover of clusterName on the arbitration peer:
// the master it replaced, the master it elected and when (unix seconds); empty when the peer has
// none. The regtest of a restart after a failover by the peer reads it (#2538).
func (repman *ReplicationManager) PeerLastElection(clusterName string) (string, string, int64, error) {
	status, err := repman.peerClusterStatus(clusterName)
	if err != nil {
		return "", "", 0, err
	}
	if n := len(status.FailoverHistory); n > 0 {
		last := status.FailoverHistory[n-1]
		return last.URL, last.ElectedMasterURL, last.UnixTimestamp, nil
	}
	return "", "", 0, nil
}

// peerClusterStatus reads clusterName's status on the arbitration peer.
func (repman *ReplicationManager) peerClusterStatus(clusterName string) (peerClusterView, error) {
	var view peerClusterView
	base, token, err := repman.peerSplitBrainLogin(clusterName)
	if err != nil {
		return view, err
	}
	req, err := http.NewRequest("GET", base+"/api/clusters/"+clusterName, nil)
	if err != nil {
		return view, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return view, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return view, fmt.Errorf("peer cluster status (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.Unmarshal(body, &view); err != nil {
		return view, fmt.Errorf("peer cluster status parse: %w", err)
	}
	return view, nil
}

// PeerFailoverMode returns clusterName's failover mode ("automatic" or "manual") on the
// arbitration peer.
func (repman *ReplicationManager) PeerFailoverMode(clusterName string) (string, error) {
	status, err := repman.peerClusterStatus(clusterName)
	if err != nil {
		return "", err
	}
	if status.Config.FailMode == "" {
		return "", errors.New("peer cluster status carries no failover mode")
	}
	return status.Config.FailMode, nil
}

// SetPeerFailoverMode sets clusterName's failover mode on the arbitration peer through its
// settings API, as an operator does (failover-mode on = manual, off = automatic), then reads
// it back: a mode the peer did not take is an error.
func (repman *ReplicationManager) SetPeerFailoverMode(clusterName, mode string) error {
	var state string
	switch mode {
	case "automatic":
		state = "off"
	case "manual":
		state = "on"
	default:
		return fmt.Errorf("unknown failover mode %q", mode)
	}
	base, token, err := repman.peerSplitBrainLogin(clusterName)
	if err != nil {
		return err
	}
	req, err := http.NewRequest("POST", base+"/api/clusters/"+clusterName+"/settings/actions/switch/failover-mode/"+state, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("peer failover-mode call failed: %w", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("peer failover-mode rejected (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	got, err := repman.PeerFailoverMode(clusterName)
	if err != nil {
		return err
	}
	if got != mode {
		return fmt.Errorf("peer failover mode is %q after setting %q", got, mode)
	}
	return nil
}

// IsHeartbeatFailureSimulated reports whether the peer heartbeat is currently severed.
// The heartbeat resolves LAST: a real partition heals only when the whole outage is
// over, so besides its own timer the heartbeat stays dark while ANY cluster on this
// instance still has a live cut (db/arbitrator/master/minority) — the simulation as a
// whole is one outage, and the peer link is the last thing to come back.
func (repman *ReplicationManager) IsHeartbeatFailureSimulated() bool {
	until := repman.sbHeartbeatFailUntil.Load()
	if until == 0 {
		// Never armed (or explicitly restored): pure cluster-level simulations
		// without a declared network split leave the peer link up.
		return false
	}
	if time.Now().Unix() < until {
		return true
	}
	// Own timer expired: the split still holds while any cluster cut is live.
	for _, cl := range repman.Clusters {
		if cl.IsSplitBrainSimulationActive() {
			return true
		}
	}
	// Whole simulation over: release the latch so a stale timestamp cannot
	// resurrect the network split during a future cluster-only simulation.
	repman.sbHeartbeatFailUntil.CompareAndSwap(until, 0)
	return false
}

func (repman *ReplicationManager) Heartbeat() {
	if cfgGroup == "arbitrator" {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlDbg, "Arbitrator cannot send heartbeat to itself. Exiting")
		return
	}

	// arbPeerList is the ARBITRATION peer list (from ArbitrationPeerHosts) — the
	// other replication-manager this node heartbeats for split-brain detection.
	// Distinct from the Cloud18 share/sale peers in PeerManager.
	var arbPeerList []string
	if repman.Conf.ArbitrationPeerHosts != "" {
		arbPeerList = strings.Split(repman.Conf.ArbitrationPeerHosts, ",")
	} else {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlDbg, "Arbitration peer not specified. Disabling arbitration")
		repman.Conf.Arbitration = false
		return
	}

	bcksplitbrain := repman.SplitBrain

	if repman.IsHeartbeatFailureSimulated() {
		// SPLITBRAIN SIMULATION: this server's network is cut for the duration.
		// A real cable cut means THIS node can no longer reach its peer, so we
		// force the server-level split brain directly instead of relying on the
		// outbound heartbeat. The block below then fires GWARN006 and pushes
		// IsSplitBrain down to every cluster — the first observable step — with
		// no dependency on the peer or any remote call.
		repman.Lock()
		repman.SplitBrain = true
		repman.Unlock()
		left := repman.sbHeartbeatFailUntil.Load() - time.Now().Unix()
		if left < 0 {
			left = 0 // own timer expired: held open by live cluster cuts, resolves with them
		}
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlInfo, "SPLITBRAIN SIMULATION: network split active (%ds left) — forcing server split-brain and pushing down to all clusters", left)
		// VSPLIT0002 — surface the darkened heartbeat in every cluster's state
		// timeline, not just the server log, so the cut is impossible to forget.
		for _, cl := range repman.Clusters {
			cl.SetState("VSPLIT0002", state.State{ErrType: "WARNING", ErrKey: "VSPLIT0002", ErrDesc: config.ClusterError["VSPLIT0002"], ErrFrom: "TEST"})
		}
	} else {
		repman.Lock()
		if repman.peerHeartbeatFailures == nil {
			repman.peerHeartbeatFailures = make(map[string]string)
		}
		repman.peerHeartbeatSameUID = false
		repman.Unlock()
		for _, arbPeer := range arbPeerList {
			repman.Lock()
			repman.SplitBrain = repman.HeartbeatPeerSplitBrain(arbPeer, bcksplitbrain)
			repman.Unlock()
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlDbg, "SplitBrain set to %t on arbitration peer %s", repman.SplitBrain, arbPeer)
		} //end check all arbitration peers
		repman.raisePeerHeartbeatStates(arbPeerList)
	}

	if bcksplitbrain != repman.SplitBrain {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlInfo, "Server split-brain state changed: %t -> %t", bcksplitbrain, repman.SplitBrain)
	}

	if repman.SplitBrain {
		repman.SetState("GWARN006", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.GlobalError["GWARN006"], repman.Status), ErrFrom: "ARB"})
		if !repman.Conf.IsEligibleForArbitration() {
			reason := "not registered or no support/partner subscription"
			if repman.Conf.Cloud18GitUser == "" {
				reason = "Cloud18GitUser is empty (registration or git pull may have failed)"
			}
			repman.SetState("GERR004", state.State{ErrType: "ERROR", ErrDesc: fmt.Sprintf(config.GlobalError["GERR004"], reason), ErrFrom: "ARB"})
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlErr, "Server arbitration not eligible: %s", reason)
		}
	}

	// Propagate the split-brain flag to every cluster, and the URLs of the
	// active/standby pair as the init containers' fallback (#1942): this instance
	// then its peer, since the namespace's REPLICATION_MANAGER_URL stays on the
	// instance that provisioned, which may be the dead one.
	repman.Lock()
	drURL := repman.bootstrapPairURLs()
	repman.Unlock()
	for _, cl := range repman.Clusters {
		cl.IsSplitBrain = repman.SplitBrain
		cl.SetBootstrapDRURL(drURL)
	}

	// Authority direction depends on calm vs split-brain:
	//   CALM        -> the SERVER level is authoritative: reinforce repman.Status
	//                  onto every cluster. A cluster that diverged (e.g. left
	//                  Standby by a prior split) is corrected to match. No
	//                  cluster-activity rollup, so a split LOSER cannot
	//                  auto-reclaim Active during calm (the bug that let a node
	//                  climb back after losing, and orphaned crm/curepipe).
	//   SPLIT-BRAIN -> the CLUSTER level is authoritative and each cluster
	//                  decides for ITSELF via the arbitrator (and runs its own
	//                  FTWRL/failover). NOTHING rolls up to the server; the
	//                  server verdict is frozen and re-asserted only when calm
	//                  returns.
	if !repman.SplitBrain {
		for _, cl := range repman.Clusters {
			if cl.IsActive() != (repman.Status == ConstMonitorActif) {
				repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlInfo, "Calm: reinforcing server status %s onto cluster %s", repman.Status, cl.Name)
				cl.SetActiveStatus(repman.Status)
			}
		}
	}

	// EVENT-DRIVEN ARBITRATOR AWARENESS: the arbitrator hears nothing in
	// steady peacetime, but every server-level TRANSITION (Active<->Standby,
	// split brain enter/leave, boot) is reported once per arbitrated cluster.
	// The report carries the cluster status: the arbitrator maintains its
	// authority LEASE from it (claim on Active, release on Standby), so it
	// always knows who legitimately drives — without any periodic traffic.
	// During split brain, refresh EVERY tick (not only on transition) so all
	// clusters' arbitrator leases stay fresh IN SYNC — none passes the freshness
	// timeout and self-promotes to winner, which is the per-cluster divergence
	// (stranded flacq). Reports fire concurrently; SetArbitratorReport reads its
	// inputs under the cluster lock so that is race-safe.
	arbTransition := repman.Status != repman.lastReportedStatus || repman.SplitBrain != repman.lastReportedSplitBrain
	if repman.Conf.Arbitration && (arbTransition || repman.SplitBrain) {
		if arbTransition {
			repman.lastReportedStatus = repman.Status
			repman.lastReportedSplitBrain = repman.SplitBrain
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlInfo, "Server transition (status=%s splitbrain=%t): reporting to arbitrator", repman.Status, repman.SplitBrain)
		}
		for _, cl := range repman.Clusters {
			if !cl.Conf.Arbitration || !cl.Conf.IsEligibleForArbitration() {
				continue
			}
			go func(c *cluster.Cluster) {
				if err := c.SetArbitratorReport(); err != nil {
					repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModHeartBeat, config.LvlDbg, "Transition report to arbitrator failed for %s: %s", c.Name, err)
				}
			}(cl)
		}
	}
}

func (repman *ReplicationManager) resolveHostIp() string {
	netInterfaceAddresses, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, netInterfaceAddress := range netInterfaceAddresses {
		networkIp, ok := netInterfaceAddress.(*net.IPNet)
		if ok && !networkIp.IP.IsLoopback() && networkIp.IP.To4() != nil {
			ip := networkIp.IP.String()
			return ip
		}
	}
	return ""
}

func (repman *ReplicationManager) Stop() {
	repman.Logrus.Info("Stop: stopping global scheduler")
	if repman.globalScheduler != nil {
		repman.globalScheduler.Stop()
	}

	// the Cloud18 logins as they are now: a refresh token rotated in the last seconds is kept (#2341)
	config.FlushCloud18Logins()

	repman.Logrus.Info("Stop: shutting down login upgrade store")
	if repman.LoginUpgradeStore != nil {
		repman.LoginUpgradeStore.Shutdown()
	}

	repman.Logrus.Info("Stop: shutting down HTTP servers")
	httpCtx, httpCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer httpCancel()

	var httpWg sync.WaitGroup
	if repman.httpServer != nil {
		httpWg.Add(1)
		go func() {
			defer httpWg.Done()
			if err := repman.httpServer.Shutdown(httpCtx); err != nil {
				repman.Logrus.Warnf("HTTP server shutdown: %v", err)
			}
		}()
	}
	if repman.apiServer != nil {
		httpWg.Add(1)
		go func() {
			defer httpWg.Done()
			if err := repman.apiServer.Shutdown(httpCtx); err != nil {
				repman.Logrus.Warnf("API server shutdown: %v", err)
			}
		}()
	}
	httpWg.Wait()
	repman.Logrus.Info("Stop: HTTP servers stopped")

	// GracefulStop waits for all in-flight RPCs; fall back to hard Stop if the
	// deadline expires so long-lived streams don't hold up shutdown.
	// Uses a dedicated context so HTTP drain time doesn't eat gRPC's budget.
	if repman.grpcServer != nil {
		grpcCtx, grpcCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer grpcCancel()
		grpcDone := make(chan struct{})
		go func() {
			repman.grpcServer.GracefulStop()
			close(grpcDone)
		}()
		select {
		case <-grpcDone:
		case <-grpcCtx.Done():
			repman.Logrus.Warn("gRPC graceful stop timed out, forcing stop")
			repman.grpcServer.Stop()
		}
	}

	if repman.mcpServer != nil {
		repman.Logrus.Info("Stop: stopping MCP server")
		repman.stopMCPServer()
	}

	if repman.MemProfile != "" {
		f, err := os.Create(repman.MemProfile)
		if err != nil {
			repman.Logrus.Fatal(err)
		}
		pprof.WriteHeapProfile(f)
		f.Close()
	}

	// Wait for previous save since this is the last save
	wt := time.Now()
	for repman.IsSavingConfig {
		time.Sleep(time.Second)
	}
	if d := time.Since(wt); d > time.Second {
		repman.Logrus.Infof("Shutdown: waited %s for in-flight save", d)
	}

	// the News view counts not written yet go with this last save (writeNewsViewsFile)
	repman.newsViewsState.flushOnSave.Store(true)
	if repman.HasActiveCluster() {
		st := time.Now()
		repman.ConfigManager.SaveConfig(repman, true)
		repman.Logrus.Infof("Shutdown: global save took %s", time.Since(st))

		if repman.Conf.GitUrl != "" {
			isNeedPush := repman.IsNeedGitPush
			for _, cl := range repman.Clusters {
				if cl.IsNeedGitPush {
					repman.Logrus.Infof("Cluster %s need Git Push", cl.Name)
					isNeedPush = true
					cl.IsNeedGitPush = false
				}
			}

			// Single-writer: only the Active server pushes (see periodic push above).
			if isNeedPush && repman.Status == ConstMonitorActif {
				repman.IsNeedGitPush = false
				gt := time.Now()
				// Shutdown fast-fail: the periodic dirty-gated push keeps config
				// already synced, so the final push is usually a no-op. Bound it to
				// 5s so a slow/hung remote can't drag the whole stop; if it exceeds,
				// abandon it (the process is exiting anyway) rather than block.
				pushed := make(chan struct{})
				go func() { repman.ConfigManager.GitPush(repman.Conf, repman.ClusterList, true); close(pushed) }()
				select {
				case <-pushed:
					repman.Logrus.Infof("Shutdown: final git push took %s", time.Since(gt))
				case <-time.After(5 * time.Second):
					repman.Logrus.Warnf("Shutdown: final git push exceeded 5s — abandoning (config already synced by the periodic push)")
				}
			}
		}
	}

	cmt := time.Now()
	repman.ConfigManager.Stop()
	repman.Logrus.Infof("Shutdown: ConfigManager.Stop took %s", time.Since(cmt))

	if !repman.IsExportPush && repman.HasActiveCluster() {
		bt := time.Now()
		repman.PushConfigToBackupDir()
		repman.Logrus.Infof("Shutdown: PushConfigToBackupDir took %s", time.Since(bt))
	}
}

func (repman *ReplicationManager) DownloadFile(url string, file string) error {
	client := http.Client{
		Timeout: 3 * time.Second,
	}
	response, err := client.Get(url)
	if err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Get File %s to %s : %s", url, file, err)
		return err
	}
	defer response.Body.Close()
	contents, err := io.ReadAll(response.Body)
	if err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Read File %s to %s : %s", url, file, err)
		return err
	}

	err = os.WriteFile(file, contents, 0644)
	if err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Write File %s to %s : %s", url, file, err)
		return err
	}
	return nil
}

func (repman *ReplicationManager) InitServicePlans() error {

	var err error
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Downloading new service plan...")

	err = repman.DownloadFile(repman.Conf.ProvServicePlanRegistry, repman.Conf.WorkingDir+"/serviceplan.csv")
	if err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "GetServicePlans download csv  %s", err)

		if _, err := os.Stat(repman.Conf.WorkingDir + "/serviceplan.csv"); os.IsNotExist(err) {
			if repman.Conf.Test {
				// copy from share if not downloadable
				misc.CopyFile(repman.Conf.ShareDir+"/serviceplan.csv", repman.Conf.WorkingDir+"/serviceplan.csv")
			} else {
				misc.CopyEmbedFSFile("serviceplan.csv", repman.Conf.WorkingDir+"/serviceplan.csv")
			}
		}
	}
	warnings, err := misc.ConvertCSVtoJSON(repman.Conf.WorkingDir+"/serviceplan.csv", repman.Conf.WorkingDir+"/serviceplan.json", ",")
	if err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "GetServicePlans ConvertCSVtoJSON %s", err)
		return err
	}
	for _, warning := range warnings {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "GetServicePlans %s", warning)
	}

	u := repman.GetExpectedUser()

	if repman.OsUser.Uid == "0" && u.Uid != "0" {
		exec.Command("chown", fmt.Sprintf("%s:%s", u.Uid, u.Gid), repman.Conf.WorkingDir+"/serviceplan.csv").Run()
		exec.Command("chown", fmt.Sprintf("%s:%s", u.Uid, u.Gid), repman.Conf.WorkingDir+"/serviceplan.json").Run()
	}

	file, err := os.ReadFile(repman.Conf.WorkingDir + "/serviceplan.json")
	if err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "failed opening file because: %s", err.Error())
		return err
	}

	type Message struct {
		Rows []config.ServicePlan `json:"rows"`
	}
	var m Message
	err = json.Unmarshal([]byte(file), &m.Rows)
	if err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "GetServicePlans  %s", err)
		return err
	}
	repman.ServicePlans = m.Rows

	return nil
}

func (repman *ReplicationManager) InitGrants() error {
	acls := []config.Grant{}
	for _, value := range config.GetGrantType() {
		var acl config.Grant
		acl.Grant = value
		acls = append(acls, acl)
	}
	repman.ServiceAcl = acls
	misc.SortByKey(repman.ServiceAcl, func(g config.Grant) string { return g.Grant })
	return nil
}

func (repman *ReplicationManager) InitRoles() error {
	roles := []config.Role{}
	for _, value := range config.GetRoleType() {
		var acl config.Role
		acl.Role = value
		roles = append(roles, acl)
	}
	repman.ServiceRoles = roles
	misc.SortByKey(repman.ServiceRoles, func(r config.Role) string { return r.Role })
	return nil
}

func (repman *ReplicationManager) ReloadTerms() error {
	var updated bool
	path := repman.Conf.WorkingDir + "/.pull/terms.md"

	finfo, err := os.Stat(path)
	if err != nil {
		return err
	}

	terms, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	new_h := md5.New()
	_, err = new_h.Write(terms)
	if err != nil {
		return err
	}

	h, ok := repman.CheckSumConfig["terms"]
	if !ok {
		updated = true
	}
	if ok && !bytes.Equal(h.Sum(nil), new_h.Sum(nil)) {
		updated = true
	}

	if updated {
		repman.CheckSumConfig["terms"] = new_h
		repman.Terms = terms
		repman.TermsDT = finfo.ModTime()
	}
	return nil
}

func IsDefault(p string, v *viper.Viper) bool {

	return false
}

// isAPILoginSilenced returns true when username appears in the
// monitoring-log-api-login-silent-users comma-separated list.
// Comparison is case-insensitive.
func (repman *ReplicationManager) isAPILoginSilenced(username string) bool {
	if repman.Conf.MonitoringLogAPILoginSilentUsers == "" {
		return false
	}
	lower := strings.ToLower(username)
	for _, u := range strings.Split(repman.Conf.MonitoringLogAPILoginSilentUsers, ",") {
		if strings.TrimSpace(strings.ToLower(u)) == lower {
			return true
		}
	}
	return false
}

// logSecurityEvent writes a structured security event to the dedicated security
// log file (when configured) AND to the main repman log at WARN level.
// event is a short machine-readable label (e.g. "api_auth_failure"),
// user is the username involved, remoteAddr is the HTTP remote address.
func (repman *ReplicationManager) logSecurityEvent(event, user, remoteAddr, msg string) {
	fields := log.Fields{
		"event":       event,
		"user":        user,
		"remote_addr": remoteAddr,
	}
	repman.Logrus.WithFields(fields).Warn(msg)
	if repman.SecurityLogrus != nil {
		repman.SecurityLogrus.WithFields(fields).Warn(msg)
	}
	repman.SecurityLogs.addSecurityEvent(event, user, remoteAddr, msg)
}

// securityLogPath derives the security log file path from the main log file path
// by inserting "-security" before the file extension.
// Examples:
//
//	/var/log/replication-manager.log  →  /var/log/replication-manager-security.log
//	/var/log/repman                   →  /var/log/repman-security
func securityLogPath(logFile string) string {
	ext := filepath.Ext(logFile)
	base := strings.TrimSuffix(logFile, ext)
	return base + "-security" + ext
}

// workloadLogPath derives the workload log file path from the main log file path
// by inserting "-workload" before the file extension.
// Examples:
//
//	/var/log/replication-manager.log  →  /var/log/replication-manager-workload.log
//	/var/log/repman                   →  /var/log/repman-workload
func workloadLogPath(logFile string) string {
	ext := filepath.Ext(logFile)
	base := strings.TrimSuffix(logFile, ext)
	return base + "-workload" + ext
}

// schemaLogPath derives the schema log file path from the main log file path
// by inserting "-schema" before the file extension.
func schemaLogPath(logFile string) string {
	ext := filepath.Ext(logFile)
	base := strings.TrimSuffix(logFile, ext)
	return base + "-schema" + ext
}

// maintenanceLogPath derives the maintenance log file path from the main log file path
// by inserting "-maintenance" before the file extension.
// Examples:
//
//	/var/log/replication-manager.log  →  /var/log/replication-manager-maintenance.log
//	/var/log/repman                   →  /var/log/repman-maintenance
func maintenanceLogPath(logFile string) string {
	ext := filepath.Ext(logFile)
	base := strings.TrimSuffix(logFile, ext)
	return base + "-maintenance" + ext
}

// GetEncryptedValueFromMemory is the value the instance's saved files keep for secret key, as
// the cluster's (cluster.GetEncryptedValueFromMemory): ok is false when it cannot be encrypted (no
// key), the key is then left out and named, never written in clear (F9).
func (repman *ReplicationManager) GetEncryptedValueFromMemory(key string) (string, bool) {
	switch key {
	case "api-credentials", "api-credentials-external":
		var tab_ApiUser []string
		lst_Users := strings.Split(repman.Conf.Secrets.Get(key).Value, ",")
		for ind := range lst_Users {
			user_pass := strings.Split(lst_Users[ind], ":")
			for _, cluster := range repman.Clusters {
				if u, ok := cluster.GetAPIUsers()[user_pass[0]]; ok {
					tab_ApiUser = append(tab_ApiUser, u.User+":"+u.Password)
					break
				}
			}
		}
		return repman.Conf.GetStableEncryptedValue(key, strings.Join(tab_ApiUser, ","))
	case "backup-restic-password":
		return repman.Conf.GetStableEncryptedValue("backup-restic-password", repman.Conf.GetDecryptedValue("backup-restic-password"))
	case "haproxy-password":
		return repman.Conf.GetStableEncryptedValue("haproxy-password", repman.Conf.GetDecryptedValue("haproxy-password"))
	case "maxscale-pass":
		return repman.Conf.GetStableEncryptedValue("maxscale-pass", repman.Conf.GetDecryptedValue("maxscale-pass"))
	case "myproxy-password":
		return repman.Conf.GetStableEncryptedValue("proxysql-password", repman.Conf.GetDecryptedValue("proxysql-password"))
	case "proxysql-password":
		if repman.Conf.IsPath(repman.Conf.ProxysqlPassword) && repman.Conf.IsVaultUsed() {
			return "", true
		}
		return repman.Conf.GetStableEncryptedValue("proxysql-password", repman.Conf.GetDecryptedValue("proxysql-password"))
	case "proxyjanitor-password":
		return repman.Conf.GetStableEncryptedValue("proxyjanitor-password", repman.Conf.GetDecryptedValue("proxyjanitor-password"))
	case "vault-secret-id":
		return repman.Conf.GetStableEncryptedValue("vault-secret-id", repman.Conf.GetDecryptedValue("vault-secret-id"))
	case "opensvc-p12-secret":
		return repman.Conf.GetStableEncryptedValue("opensvc-p12-secret", repman.Conf.GetDecryptedValue("opensvc-p12-secret"))
	case "backup-restic-aws-access-secret":
		return repman.Conf.GetStableEncryptedValue("backup-restic-aws-access-secret", repman.Conf.GetDecryptedValue("backup-restic-aws-access-secret"))
	case "backup-streaming-aws-access-secret":
		return repman.Conf.GetStableEncryptedValue("backup-streaming-aws-access-secret", repman.Conf.GetDecryptedValue("backup-streaming-aws-access-secret"))
	case "arbitration-external-secret":
		return repman.Conf.GetStableEncryptedValue("arbitration-external-secret", repman.Conf.GetDecryptedValue("arbitration-external-secret"))
	case "alert-pushover-user-token":
		return repman.Conf.GetStableEncryptedValue("alert-pushover-user-token", repman.Conf.GetDecryptedValue("alert-pushover-user-token"))
	case "alert-pushover-app-token":
		return repman.Conf.GetStableEncryptedValue("alert-pushover-app-token", repman.Conf.GetDecryptedValue("alert-pushover-app-token"))
	case "alert-alertmanager-password", "alert-alertmanager-bearer-token", "alert-telegram-bot-token":
		return repman.Conf.GetStableEncryptedValue(key, repman.Conf.GetDecryptedValue(key))
	case "mail-smtp-password":
		return repman.Conf.GetStableEncryptedValue("mail-smtp-password", repman.Conf.GetDecryptedValue("mail-smtp-password"))
	case "assistant-llm-api-key":
		return repman.Conf.GetStableEncryptedValue(key, repman.Conf.GetDecryptedValue(key))
	case "api-oauth-client-secret":
		return repman.Conf.GetStableEncryptedValue("api-oauth-client-secret", repman.Conf.GetDecryptedValue("api-oauth-client-secret"))
	case "cloud18-gitlab-password":
		return repman.Conf.GetStableEncryptedValue("cloud18-gitlab-password", repman.Conf.GetDecryptedValue("cloud18-gitlab-password"))
	case "git-acces-token":
		return repman.Conf.GetStableEncryptedValue("git-acces-token", repman.Conf.GetDecryptedValue("git-acces-token"))
	case "git-pull-access-token":
		return repman.Conf.GetStableEncryptedValue("git-pull-access-token", repman.Conf.GetDecryptedValue("git-pull-access-token"))
	case "vault-token":
		return repman.Conf.GetStableEncryptedValue("vault-token", repman.Conf.GetDecryptedValue("vault-token"))
	case "monitoring-tunnel-credential", "registry-consul-credential", "registry-consul-token", "mysqlrouter-pass",
		"cloud18-domain-secret":
		return repman.Conf.GetStableEncryptedValue(key, repman.Conf.GetDecryptedValue(key))
	default:
		return "", true
	}
}

// writeSecretLine writes the line of secret key to w, its value as the instance's saved files keep
// it (encrypted, GetEncryptedValueFromMemory), nothing for an empty one, or adds key to withheld
// when the value cannot be encrypted (no key): never written in clear (F9), GERR006 names it.
func (repman *ReplicationManager) writeSecretLine(w io.StringWriter, key string, withheld *[]string) {
	v, ok := repman.GetEncryptedValueFromMemory(key)
	if !ok {
		*withheld = append(*withheld, key)
		return
	}
	if v != "" {
		w.WriteString(key + " = \"" + v + "\"\n")
	}
}

func (repman *ReplicationManager) Overwrite() (bool, error) {
	var has_changed bool

	if repman.Conf.ConfRewrite {
		file, err := os.OpenFile(repman.Conf.WorkingDir+"/overwrite.toml", os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0666)
		if err != nil {
			if os.IsPermission(err) {
				repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn, "File permission denied: %s", repman.Conf.WorkingDir+"/overwrite.toml")
			}
			return false, err
		}
		defer file.Close()

		readconf, _ := toml.Marshal(repman.Conf)
		t, _ := toml.LoadBytes(readconf)
		s := t
		keys := t.Keys()
		keys = misc.SortKeysAsc(keys)

		// the secrets that cannot be encrypted (no key): left out, never written in clear (F9)
		var withheld []string
		for _, key := range keys {
			v, ok := repman.Conf.GetImmuableFlag(key)
			if !ok {
				s.Delete(key)
			} else {
				if ok && fmt.Sprintf("%v", s.Get(key)) == fmt.Sprintf("%v", v) && (repman.Conf.Secrets.Get(key).Value == repman.Conf.Secrets.Get(key).OldValue || repman.Conf.Secrets.Get(key).OldValue == "") {
					s.Delete(key)
				} else if _, ok = repman.Conf.Secrets.Lookup(key); ok && repman.Conf.Secrets.Get(key).Value != v {
					v, encrypted := repman.GetEncryptedValueFromMemory(key)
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
			if _, secret := repman.Conf.Secrets.Lookup(key); secret && repman.Conf.EncryptSecretInTree(s, key, repman.GetEncryptedValueFromMemory) {
				withheld = append(withheld, key)
			}
		}
		repman.secretsWithheld.Set("overwrite.toml", withheld)

		file.WriteString("[overwrite-default]\n")
		s.WriteTo(file)

		new_h := md5.New()
		if _, err := io.Copy(new_h, file); err != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn, "Error during Overwriting: %s", err)
		}

		h, ok := repman.CheckSumConfig["overwrite"]
		if !ok {
			has_changed = true
		}
		if ok && !bytes.Equal(h.Sum(nil), new_h.Sum(nil)) {
			has_changed = true
		}

		repman.CheckSumConfig["overwrite"] = new_h

	}

	return has_changed, nil
}

func (repman *ReplicationManager) SaveDynamic() (bool, error) {
	var has_changed bool

	filePath := repman.Conf.WorkingDir + "/default.toml"
	header := "[saved-default]\ntitle = \"default\" \n"
	// the previous content: the orchestrator blocks' changes go to the event log (peers)
	previous, previousErr := os.ReadFile(filePath)

	// Marshal and write TOML configuration
	readconf, err := toml.Marshal(repman.Conf)
	if err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Error marshalling toml: %s", err)
		return false, err
	}

	// Load TOML and sort keys
	t, err := toml.LoadBytes(readconf)
	if err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Error loading toml: %s", err)
		return false, err
	}

	s := t
	keys := t.Keys()
	keys = misc.SortKeysAsc(keys)

	// The content is built in memory, then written durably (misc.WriteFileDurable): the file
	// holds the instance's secrets, encrypted, and was truncated then written in place, so a
	// crash in the middle left it cut.
	var file bytes.Buffer

	// Write header
	file.WriteString(header)

	// the secrets that cannot be encrypted (no key): left out, never written in clear (F9)
	var withheld []string
	for _, key := range keys {
		_, ok := repman.Conf.GetImmuableFlag(key)
		_, dynamic := repman.Conf.GetDynamicFlag(key)
		_, secret := repman.Conf.Secrets.Lookup(key)
		if ok {
			s.Delete(key)
		} else if secret && dynamic {
			// a secret the dynamic config store holds (#2075): written whatever its raw
			// field says, a value set at runtime survives the restart
			repman.writeSecretLine(&file, key, &withheld)
			s.Delete(key)
		} else {
			v, ok := repman.DefaultFlagMap[key]
			if ok {
				if fmt.Sprintf("%v", s.Get(key)) == fmt.Sprintf("%v", v) && !(key == "prov-orchestrator" && dynamic) {
					// at its default: not written. The default orchestrator the admin marked is
					// kept even at the setting's default: marked, a single block is not the default (#2657)
					s.Delete(key)
				} else {
					if _, ok = repman.Conf.Secrets.Lookup(key); ok {
						//to encrypt credentials before writting in the config file
						repman.writeSecretLine(&file, key, &withheld)
						s.Delete(key)
					}
				}
			} else {
				s.Delete(key)
			}
		}
	}
	repman.secretsWithheld.Set("default.toml", withheld)

	s.WriteTo(&file)
	// the server's credential stores, unless a config file sets them (then they are the file's)
	if _, pinned := repman.Conf.GetImmuableFlag("server-secret-kv"); !pinned {
		kvs, err := repman.Conf.SecretKvsTomlAt(config.SecretKvLevelServer, "saved-default")
		if err != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Error rendering the server credential stores: %s", err)
			return false, err
		}
		file.WriteString(kvs)
	}
	// the orchestrator blocks set at runtime, top-level [orchestrator.<name>] tables, their
	// secrets encrypted (F9); those of the configuration files are never written (T16)
	blocks, withheld, err := repman.Conf.OrchestratorBlocksToml()
	if err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Error rendering the orchestrator blocks: %s", err)
		return false, err
	}
	if len(withheld) > 0 {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Orchestrator secrets not saved: %s: %s", strings.Join(withheld, ", "), config.ErrOrchestratorSecretNoKey)
	}
	file.WriteString(blocks)
	if previousErr == nil {
		// a first save is a baseline, not a change (as the clusters' saves); the diff is against
		// the content of the last save whose events were appended, so a failed append is retried
		repman.emitOrchestratorBlockEvents(previous, file.Bytes())
	}
	if err := misc.WriteFileDurable(filePath, file.Bytes(), 0o640, ".default.toml-*.tmp"); err != nil {
		if os.IsPermission(err) {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn, "File permission denied: %s", filePath)
		} else {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Error writing file %s: %s", filePath, err)
		}
		return false, err
	}
	//fmt.Printf("SAVE repman IMMUABLE MAP : %s", repman.Conf.ImmuableFlagMap)
	//fmt.Printf("SAVE repman DYNAMIC MAP : %s", repman.Conf.DynamicFlagMap)
	// Kept as it was: the former code copied from the file's end (after its writes), so this hash
	// never covers the content and "changed" is true only at the first save. Out of the scope of
	// the durable write; to be fixed on its own.
	new_h := md5.New()

	h, ok := repman.CheckSumConfig["saved"]
	if !ok {
		has_changed = true
	}
	if ok && !bytes.Equal(h.Sum(nil), new_h.Sum(nil)) {
		has_changed = true
	}

	repman.CheckSumConfig["saved"] = new_h

	return has_changed, nil
}

func (repman *ReplicationManager) SaveImmutable() (bool, error) {
	var has_changed bool

	// Get Sorted Keys
	keys := make([]string, 0)
	for key := range config.CopyImmuableFlags(repman.Conf.ImmuableFlagMap) {
		keys = append(keys, key)
	}

	keys = misc.SortKeysAsc(keys)

	// Open file and
	file2, err := os.OpenFile(repman.Conf.WorkingDir+"/immutable.toml", os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0666)
	if err != nil {
		if os.IsPermission(err) {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn, "File permission denied: %s", repman.Conf.WorkingDir+"/immutable.toml")
		}
		return false, err
	}
	defer file2.Close()

	// the secrets that cannot be encrypted (no key): left out, never written in clear (F9)
	var withheld []string
	defer func() { repman.secretsWithheld.Set("immutable.toml", withheld) }()
	for _, key := range keys {
		if config.IsAliasKey(key) {
			// a legacy name is never written: its current name carries the value, encrypted
			// when it is a secret (F9)
			continue
		}
		val, _ := repman.Conf.GetImmuableFlag(key)
		_, ok := repman.Conf.Secrets.Lookup(key)
		if ok {
			repman.writeSecretLine(file2, key, &withheld)
		} else {
			if fmt.Sprintf("%T", val) == "string" {
				file2.WriteString(key + " = \"" + fmt.Sprintf("%v", val) + "\"\n")
			} else {
				file2.WriteString(key + " = " + fmt.Sprintf("%v", val) + "\n")
			}
		}
	}

	new_h := md5.New()
	if _, err := io.Copy(new_h, file2); err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn, "Error during Overwriting: %s", err)
	}

	h, ok := repman.CheckSumConfig["immutable"]
	if !ok {
		has_changed = true
	}
	if ok && !bytes.Equal(h.Sum(nil), new_h.Sum(nil)) {
		has_changed = true
	}

	repman.CheckSumConfig["immutable"] = new_h

	return has_changed, nil
}

func (repman *ReplicationManager) SetIsSavingConfig(val bool) {
	repman.IsSavingConfig = val
}

// Save is the event: mark the global/[Default] config needs-save. The repman
// config-sync gate (serve loop) consumes it and runs SaveCallBack. No I/O.
// CredentialChain is the server's credential store chain for its own config (#2075): the
// global settings read and write credentials through it. Built for the current Conf, again
// when a reload replaces it.
func (repman *ReplicationManager) CredentialChain() *kvstore.Chain {
	repman.credChainMu.Lock()
	defer repman.credChainMu.Unlock()
	if repman.credChain == nil || repman.credChain.Conf() != repman.Conf {
		// the server secrets' versions first, as a cluster's (CREDENTIAL_STORES.md "Two levels")
		repman.credChain = kvstore.NewVersionedChain(repman.Conf, repman.Save, repman.serverVersionStore())
		// each change of a server secret goes to every server credential store
		repman.credChain.OnSet(repman.onServerCredentialChange)
	}
	return repman.credChain
}

func (repman *ReplicationManager) Save() {
	repman.IsNeedConfigSave = true
}

// SaveCallBack persists the global/[Default] config; invoked by the config-sync
// gate and by synchronous callers (SaveConfig(repman, true)).
func (repman *ReplicationManager) SaveCallBack() error {
	return repman.SaveGlobalConfigs()
}

// SaveGlobalConfigs persists the global/[Default] server config (dynamic,
// immutable, overwrite). It is the former body of Save().
func (repman *ReplicationManager) SaveGlobalConfigs() error {
	var err error

	// CheckSumConfig is allocated at startup in SetDefaultFlags, before any save can run.
	// This guard is defensive insurance for callers that construct a ReplicationManager
	// without that path (e.g. tests): writing to a nil map panics, so never let a save
	// reach the writes below with the map unset.
	if repman.CheckSumConfig == nil {
		repman.CheckSumConfig = make(map[string]hash.Hash)
	}

	_, file, no, ok := runtime.Caller(1)
	if ok {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlDbg, "Saved called from %s#%d\n", file, no)
	}

	// the server secrets' versioned file, pushed with default.toml (logged on a failure; the
	// version store stays dirty for the next save)
	repman.writeServerSecretFile()

	// the News view counts, at most once a day and at a clean stop (server_news.go)
	repman.writeNewsViewsFile(time.Now())

	has_changed := false

	if repman.Conf.ConfRewrite {
		// Dynamic
		has_changed, err = repman.SaveDynamic()
		if err != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "error while saving dynamic params: %v", err)
			return err
		}

		// Checksum decrypted value to prevent unnecessary file
		new_ih, err := repman.Conf.GetImmutableChecksum()
		if err != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn, "Error during checksum immutable config: %s", err)
		}
		old_ih, ok := repman.CheckSumConfig["plain-immutable"]

		new_sh, err := repman.Conf.GetSecretChecksum()
		if err != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn, "Error during checksum secret config: %s", err)
		}
		old_sh, ok2 := repman.CheckSumConfig["plain-secret"]

		non_secret_change := !ok || !bytes.Equal(old_ih.Sum(nil), new_ih.Sum(nil))
		secret_change := !ok2 || !bytes.Equal(old_sh.Sum(nil), new_sh.Sum(nil))
		if non_secret_change {
			repman.CheckSumConfig["plain-immutable"] = new_ih
		}

		if secret_change {
			repman.CheckSumConfig["plain-secret"] = new_sh
		}

		// Only save if the value is changed, or if the file left a secret out (no key): written
		// again at each save, the secret comes back encrypted once the key can be read (GERR006)
		if non_secret_change || secret_change || repman.secretsWithheld.In("immutable.toml") {

			// a rewrite for a secret left out alone pushes nothing (the file is not staged)
			has_changed = has_changed || non_secret_change || secret_change
			// Save the immutable configuration file
			_, err := repman.SaveImmutable()
			if err != nil {
				repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn, "Error during save repman immutable config: %s", err)
				return err
			}
		}

		_, err = repman.Overwrite()
		if err != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn, "Error during Overwriting: %s", err)
		}

	}

	repman.IsNeedGitPush = has_changed

	return nil
}

func (repman *ReplicationManager) GetAppTemplates() error {
	err := repman.GetAppTemplatesForCluster("")
	repman.CheckAllAppTemplateDrift()
	return err
}

// CheckAllAppTemplateDrift checks every cluster's apps against their templates (APPERR019,
// APP_CONFIG_SECTION.md): on the template refresh and after a template is changed from the API,
// never per tick (T17).
func (repman *ReplicationManager) CheckAllAppTemplateDrift() {
	for _, name := range repman.ClusterList {
		if cl := repman.getClusterByName(name); cl != nil {
			cl.CheckAppTemplateDrift()
		}
	}
}

func (repman *ReplicationManager) GetAppTemplatesForCluster(clusterName string) error {
	filelist, _ := repman.GetAppTemplatesFromLocal(clusterName)

	// Per-cluster repo (uses cluster config if cluster exists, else server default)
	var clusterConf *config.Config
	if cl := repman.getClusterByName(clusterName); cl != nil {
		clusterConf = cl.Conf
	} else {
		clusterConf = repman.Conf
	}
	if repolist, err := clusterConf.LoadAppTemplateList(); err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error loading cluster app template list: %v", err)
	} else {
		filelist = append(filelist, repolist...)
	}

	repman.ServiceTemplates = filelist
	return nil
}

// listTomlNamesFromDir walks one level of subdirectories and returns slash-separated
// names relative to dir (without the .toml extension).
func (repman *ReplicationManager) listTomlNamesFromDir(dir string) []string {
	var names []string
	list, err := os.ReadDir(dir)
	if err != nil {
		return names
	}
	for _, entry := range list {
		if !entry.IsDir() {
			if ext := filepath.Ext(entry.Name()); ext == ".toml" {
				names = append(names, strings.TrimSuffix(entry.Name(), ext))
			}
			continue
		}
		subdir := filepath.Join(dir, entry.Name())
		sublist, err := os.ReadDir(subdir)
		if err != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr,
				"Error reading template subdirectory %s: %v", subdir, err)
			continue
		}
		for _, subentry := range sublist {
			if ext := filepath.Ext(subentry.Name()); ext == ".toml" {
				names = append(names, filepath.ToSlash(filepath.Join(entry.Name(), strings.TrimSuffix(subentry.Name(), ext))))
			}
		}
	}
	return names
}

// GetAppTemplatesFromLocal returns the deduplicated template list visible to clusterName.
// Templates from the cluster-specific dir shadow same-named global templates.
// Pass an empty clusterName to get only global templates.
func (repman *ReplicationManager) GetAppTemplatesFromLocal(clusterName string) ([]string, error) {
	seen := make(map[string]bool)
	var result []string

	addUnique := func(names []string) {
		for _, n := range names {
			if n != "" && !seen[n] {
				seen[n] = true
				result = append(result, n)
			}
		}
	}

	// 1. Shared (embedded) templates — names have no prefix
	files, err := share.ListFilesInSharedDir(repman.Conf.WithEmbed, repman.Conf.ShareDir, "app/templates")
	if err != nil {
		// Backward-compatible fallback for older shared layouts.
		files, err = share.ListFilesInSharedDir(repman.Conf.WithEmbed, repman.Conf.ShareDir, "app/deployments")
	}
	if err == nil {
		for _, file := range files {
			if filepath.Ext(file) == ".toml" {
				addUnique([]string{"shared/" + strings.TrimSuffix(file, filepath.Ext(file))})
			}
		}
	}

	// 2. Cluster-specific templates (higher priority within the cluster)
	if clusterName != "" {
		clusterDir := filepath.Join(repman.Conf.WorkingDir, clusterName, ".templates", "apps")
		_ = os.MkdirAll(clusterDir, 0750)
		addUnique(repman.listTomlNamesFromDir(clusterDir))
	}

	// 3. Global templates
	globalDir := cluster.GlobalTemplatesRoot(repman.Conf.WorkingDir)
	_ = os.MkdirAll(globalDir, 0750)
	addUnique(repman.listTomlNamesFromDir(globalDir))

	return result, nil
}

// InitSharedAppTemplates seeds {WorkingDir}/.templates/apps/ from the
// embedded/shared app/templates directory on startup. Existing files are not
// overwritten so local edits are preserved.
func (repman *ReplicationManager) InitSharedAppTemplates() {
	destRoot := cluster.GlobalTemplatesRoot(repman.Conf.WorkingDir)
	if err := os.MkdirAll(destRoot, 0750); err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
			"InitSharedAppTemplates: cannot create directory %s: %v", destRoot, err)
		return
	}

	files, err := share.ListFilesInSharedDir(repman.Conf.WithEmbed, repman.Conf.ShareDir, "app/templates")
	if err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
			"InitSharedAppTemplates: cannot list shared templates: %v", err)
		return
	}

	for _, file := range files {
		if filepath.Ext(file) != ".toml" {
			continue
		}
		dest := filepath.Join(destRoot, file)
		if _, err := os.Stat(dest); err == nil {
			continue
		}
		content, err := share.ReadFileFromSharedDir(repman.Conf.WithEmbed, repman.Conf.ShareDir, "app/templates/"+file)
		if err != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
				"InitSharedAppTemplates: cannot read %s: %v", file, err)
			continue
		}
		if err := os.WriteFile(dest, content, 0640); err != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
				"InitSharedAppTemplates: cannot write %s: %v", dest, err)
		}
	}
}

// startMCPServer creates and starts the MCP server from the current settings
// (issue #1838). With the default transport "api" it only registers the tools:
// the endpoints are served by the API listeners through handlerMuxMCP.
func (repman *ReplicationManager) startMCPServer() {
	repman.mcpMutex.Lock()
	defer repman.mcpMutex.Unlock()
	if repman.mcpServer != nil {
		return
	}
	repman.mcpServer = repmanmcp.NewMCPServer(repman, repman.Conf, repman.Logrus)
	srv := repman.mcpServer
	go func() {
		if err := srv.Start(context.Background()); err != nil {
			repman.Logrus.Errorf("MCP server error: %v", err)
		}
	}()
}

// stopMCPServer stops and forgets the MCP server; /api/mcp answers 404 afterwards.
func (repman *ReplicationManager) stopMCPServer() {
	repman.mcpMutex.Lock()
	defer repman.mcpMutex.Unlock()
	if repman.mcpServer == nil {
		return
	}
	repman.mcpServer.Stop()
	repman.mcpServer = nil
}

// restartMCPServer applies a changed mcp-* setting live: tools, auth and
// transport are fixed at creation, so the server is rebuilt.
func (repman *ReplicationManager) restartMCPServer() {
	repman.stopMCPServer()
	if repman.Conf.MCPServ {
		repman.startMCPServer()
	}
}

// handlerMuxMCP serves /api/mcp/* on the HTTP and HTTPS API listeners: the SSE
// stream and the message endpoint, behind the MCP bearer middleware (login JWT
// or API token) and the per-tool ACL. 404 when the MCP server is off.
func (repman *ReplicationManager) handlerMuxMCP(w http.ResponseWriter, r *http.Request) {
	repman.mcpMutex.Lock()
	srv := repman.mcpServer
	repman.mcpMutex.Unlock()
	if srv == nil || !repman.Conf.MCPServ {
		http.Error(w, "MCP server is not enabled (mcp-server)", http.StatusNotFound)
		return
	}
	srv.Handler().ServeHTTP(w, r)
}

// configSyncGate runs one cycle of the config-sync gate in its guarded goroutine: the single
// writer of the config files and the git push (T25, doc/implementation/config/CONFIG_SYNC.md).
// The main loop calls it every 60 ticks (warnBusy: a cycle still running then is GWARN013), and
// on the next tick when a cluster waits for a save (WaitConfigSaved: a regression test, an API
// call that reads the file just saved), so the waiter gets the same gate cycle a tick later
// instead of up to a full period. safetyDue forces the push (GitMonitoringTicker).
func (repman *ReplicationManager) configSyncGate(safetyDue bool, warnBusy bool) {
	if repman.gitSyncBusy.CompareAndSwap(false, true) {
		go func() {
			defer repman.gitSyncBusy.Store(false)
			// Cycle timing (#1852): a cycle longer than the gate period is
			// what makes the next gate find it busy (GWARN013). Say WHERE the
			// time went instead of guessing at the network.
			cycleStart := time.Now()
			var saveDur, gitDur time.Duration
			period := time.Duration(repman.Conf.MonitoringTicker) * 60 * time.Second
			defer func() {
				if total := time.Since(cycleStart); total > period {
					repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn,
						"Config sync cycle took %s, longer than its %s period: save %s, git push %s", total.Round(time.Millisecond), period, saveDur.Round(time.Millisecond), gitDur.Round(time.Millisecond))
				}
			}()

			// 1. SAVE phase. The active/standby authority for config-sync is
			// the server (repman.Status, gated above), not the per-cluster
			// cl.IsActive(): config persistence is a server-level concern (one
			// repman, one git repo, one pusher). A cluster in split-brain
			// standby on an active repman still has its config persisted —
			// orthogonal to its orchestration state.
			//
			// Fan out per cluster: each SaveCallBack writes only its own
			// cluster's files (no shared state), plus the global config, so
			// they run concurrently. wg.Wait() before the push keeps the
			// save-before-push ordering that makes the single-writer push safe
			// without locks (doc/implementation/config/CONFIG_SYNC.md #3).
			var savewg sync.WaitGroup
			for _, cl := range repman.Clusters {
				if cl == nil {
					continue
				}
				cl.IsNeedConfigSave = false
				savewg.Add(1)
				go func(c *cluster.Cluster) {
					defer savewg.Done()
					if err := c.SaveCallBack(); err != nil {
						repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Config save failed for %s: %s", c.Name, err)
					}
				}(cl)
			}
			repman.IsNeedConfigSave = false
			savewg.Add(1)
			go func() {
				defer savewg.Done()
				if err := repman.SaveGlobalConfigs(); err != nil {
					repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Global config save failed: %s", err)
				}
			}()
			savewg.Wait()
			saveDur = time.Since(cycleStart)

			// Local config persistence (the SAVE phase above) is done and is
			// INDEPENDENT of git: it must always run on the active repman. Only the
			// git PUSH below needs a configured remote -- a missing or failing git
			// remote must never prevent local file persistence.
			if repman.Conf.GitUrl == "" {
				return
			}

			// 2. PUSH phase (dirty-gated). IsNeedGitPush was just set by
			// SaveCallBack above when config actually changed.
			configDirty := repman.IsNeedGitPush
			for _, cl := range repman.Clusters {
				if cl != nil && cl.IsNeedGitPush {
					configDirty = true
					break
				}
			}
			if !configDirty && !safetyDue {
				return
			}
			// Clear the dirty flags: this push carries the changes. A
			// failed push is recovered by the next safetyDue cycle.
			repman.IsNeedGitPush = false
			for _, cl := range repman.Clusters {
				if cl != nil {
					cl.IsNeedGitPush = false
				}
			}
			// Peer-symmetric config sync: replay peer config change
			// events (event-changed.<id>.log, fetched from the remote
			// without touching the working tree) before the push so
			// replayed changes land in this same cycle. See
			// doc/implementation/config/CONFIG_EVENT_LOG.md.
			repman.ReplayPeerConfigEvents()
			gitStart := time.Now()
			repman.ConfigManager.GitPush(repman.Conf, repman.ClusterList, true)
			gitDur = time.Since(gitStart)
		}()
	} else if warnBusy {
		repman.SetState("GWARN013@gitsync", state.State{ErrType: "WARNING", ErrKey: "GWARN013", ErrDesc: fmt.Sprintf(config.GlobalError["GWARN013"], "git config sync"), ErrFrom: "REPMAN"})
	}
}

// clusterWaitsConfigSave tells whether a cluster waits for a save of the config-sync gate.
func (repman *ReplicationManager) clusterWaitsConfigSave() bool {
	for _, cl := range repman.Clusters {
		if cl != nil && cl.WaitsConfigSave() {
			return true
		}
	}
	return false
}

// applyWebhookPolicy sets what the alert webhooks may reach: private networks refused on a Cloud18
// instance, allowed on-premise; alert-webhook-allowed-networks are exceptions in both modes
// (never the link-local and metadata ranges). An unreadable list keeps the exceptions out.
func (repman *ReplicationManager) applyWebhookPolicy() error {
	allowed, err := netguard.ParseNetworks(repman.Conf.AlertWebhookAllowedNetworks)
	if err != nil {
		allowed = nil
	}
	netguard.SetWebhookPolicy(netguard.Policy{AllowPrivate: !repman.Conf.Cloud18, Allowed: allowed})
	return err
}
