// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/credstore"
	"github.com/signal18/replication-manager/opensvc"
)

// Orchestrator drives the services of a cluster on one infrastructure: it creates, starts,
// stops and removes the database, proxy and app services, holds the shared secret the
// services read, and knows the nodes they run on. One value per orchestrator (today the
// one synthesized from the cluster's prov-orchestrator and its flat keys, see
// newOrchestratorList); the cluster's servers resolve to one of them (cluster.orchestrator).
//
// Every method is synchronous and returns its error. A facet whose concept does not exist
// on a backend returns ErrOrchestratorNotSupported, never nil. The orchestration itself
// (the fan-out, the cookies, the failover state, provisioningMutex, the client script hooks
// of prov_scripts.go) stays in prov.go and calls these methods; it is not in the interface.
// Design: doc/implementation/cluster/ORCHESTRATOR_INTERFACE.md (#333, #338, #1775).
type Orchestrator interface {
	OrchestratorInfo
	NodeInventory
	DatabaseOrchestrator
	ProxyOrchestrator
	AppOrchestrator
	SecretOrchestrator
	TerminalOrchestrator
	HostOrchestrator
	ServiceObserver
}

// ServiceObserver reads what the orchestrator observes of a service, without acting on it.
type ServiceObserver interface {
	// ServiceInstances is each instance of the service named serviceName (a database server's, a
	// proxy's or an app's GetServiceName) as the orchestrator observes it now: its node, its
	// availability, its monitor state, frozen, stopped on purpose, provisioned. None: the
	// service does not exist there. ErrOrchestratorNotSupported: the orchestrator does not tell
	// (the monitor's own state of the service is then all there is).
	ServiceInstances(serviceName string) ([]ServiceInstance, error)
	// ScrapeResourceSensors measures the apps and proxies of the cluster from the backend's own
	// metrics and records the readings (the compute sensor). ErrOrchestratorNotSupported: the
	// backend gives none.
	ScrapeResourceSensors() error
}

// ServiceInstance is one instance of a service as its orchestrator observes it.
type ServiceInstance struct {
	Node         string `json:"node"`
	Avail        string `json:"avail"`        // up, down, warn, stdby up, stdby down, n/a
	MonitorState string `json:"monitorState"` // idle, starting, stopping, stop failed...
	Frozen       bool   `json:"frozen"`       // the operator froze it: never started nor stopped on its own
	Stopped      bool   `json:"stopped"`      // stopped on purpose: a stop, never a crash
	Provisioned  string `json:"provisioned"`  // true, false, mixed, n/a
}

// Running: the instance runs, or is on its way up.
func (i ServiceInstance) Running() bool {
	return i.Avail == "up" || i.Avail == "warn" || i.Avail == "stdby up" || strings.HasPrefix(i.MonitorState, "start")
}

// OrchestratorInfo identifies an orchestrator and states what it can do.
type OrchestratorInfo interface {
	// Name is the configured name; for an orchestrator synthesized from the flat keys, the type.
	Name() string
	// Type is one of config.ConstOrchestratorOpenSVC, ConstOrchestratorKubernetes,
	// ConstOrchestratorOnPremise, ConstOrchestratorLocalhost, ConstOrchestratorSlapOS.
	Type() string
	Traits() OrchestratorTraits
	// Layout is where the database service keeps its data, configuration, binaries and socket.
	Layout(server *ServerMonitor) ServiceLayout
	ProxyLayout(prx DatabaseProxy) ServiceLayout
	// Check tells whether the orchestrator answers: reachable, credentials accepted.
	Check() error
}

// OrchestratorTraits are facts about a backend, not per-cluster settings: the settings that
// refine a trait (prov-net-cni, haproxy-mode, prov-*-start-fetch-config) stay where they
// are and are tested beside it. They replace the "== OpenSVC || == Kubernetes" checks. The cluster
// API (GET /api/clusters/{cluster}, orchestratorTraits) hands them to the GUI, which shows an action
// from the trait that gates it on the server, never from a list of types.
type OrchestratorTraits struct {
	IsContainer                   bool `json:"isContainer"`                   // the services are containers: configurator/configurator_get.go isContainerOrchestrator, the provisioned TLS CA path, the xtrabackup image, the run-as UID
	HasDNS                        bool `json:"hasDns"`                        // the services have a DNS name: prx_has.go, app_has.go HasDNS
	HasSharedSecret               bool `json:"hasSharedSecret"`               // a secret object the services read: store_orchestrator.go
	HasPlacement                  bool `json:"hasPlacement"`                  // the agents mean something: prov-db-agents, placementNode, CheckClusterServiceAgents
	HasPlanDisk                   bool `json:"hasPlanDisk"`                   // the provisioned disk is the plan's: srv_binlog_budget.go planDiskBytes
	HasImage                      bool `json:"hasImage"`                      // the service runs an image: prov_image.go ResolveDatabaseImage, the two-phase pull upgrade
	RunsJobsInContainer           bool `json:"runsJobsInContainer"`           // the jobs run in a container beside the database: cluster_chk.go WARN0170 gate, cluster_sec_job_login.go
	StartFetchesConfig            bool `json:"startFetchesConfig"`            // a start re-fetches the configuration: prov.go startReappliesProxyConfig
	ProvisionsNewHosts            bool `json:"provisionsNewHosts"`            // a child or self-service cluster can be provisioned on new servers: server_child_cluster.go, server_selfservice.go
	HasTerminal                   bool `json:"hasTerminal"`                   // a shell into the service container: server_tty.go, api.go
	HasAtomicRestart              bool `json:"hasAtomicRestart"`              // a restart that is not a stop then a start: api_database.go restartSupportedForOrchestrator
	HasHost                       bool `json:"hasHost"`                       // the backend drives the machine under a database server (a hypervisor): the HostOrchestrator facet, the host step of the rolling upgrade
	HostIsLocal                   bool `json:"hostIsLocal"`                   // the database runs on the monitor's own host: a command for the database host runs locally (srv_volume_snapshot.go)
	HostBySSH                     bool `json:"hostBySsh"`                     // the database host is reached over SSH (onpremise-ssh): a command for the database host runs there (srv_volume_snapshot.go)
	UpgradesByScript              bool `json:"upgradesByScript"`              // an upgrade is the backend's own script (UpgradeDatabaseService), no image passes: the action workflow's upgrade (cluster_action.go rollingPolicyFor, cluster_action_members.go)
	DefinitionReplaces            bool `json:"definitionReplaces"`            // a change pushed to a live service definition makes the backend's controller replace the running instance (a Kubernetes Deployment): an upgrade's image is pushed after the stop, and the push of its pull pass is the upgrade itself
	AppResourceSensor             bool `json:"appResourceSensor"`             // the backend gives an app's service the resource sensor sidecar (prov_opensvc_app.go, with monitoring-system-resources): resource_sensor_state.go appHasResourceSensor
	MakesDiskFS                   bool `json:"makesDiskFs"`                   // the backend makes the database's filesystem from prov-db-disk-fs (zfs datasets, the split path layout under .system): cluster_split_path.go SplitPathAtCreation
	StartAppliesConfig            bool `json:"startAppliesConfig"`            // a start renders and applies the proxy's configuration itself, whatever prov-proxy-start-fetch-config says (the processes on the monitor's host): prov.go startReappliesProxyConfig
	VolumeOwnedByStorage          bool `json:"volumeOwnedByStorage"`          // a data volume without prov-db-volume-uid keeps the owner its storage gives it (a persistent volume claim): prov.go dbRunAsVolumeMismatchFor
	DefinitionPushedBeforeRestart bool `json:"definitionPushedBeforeRestart"` // the rolling upgrade pushes each node's service definition before the restarts, inert until the node restarts: cluster_roll_plan.go
	AlwaysProvisioned             bool `json:"alwaysProvisioned"`             // the services exist before replication-manager (the client's hosts): a cluster is provisioned as soon as it is declared, cluster_has.go IsProvisioned
	HasServiceConfigKeys          bool `json:"hasServiceConfigKeys"`          // each service has config keys its containers read (AppConfigKey): srv_job_postgres.go
	RunsInPartition               bool `json:"runsInPartition"`               // each service runs in its own partition: it binds its host's address and keeps its data and configuration under the partition's directory (srv_cnf.go, srv_get.go, prx_get.go, app_get.go)
}

// ServiceLayout is where a service keeps its data, configuration, binaries and socket, and
// what it binds to. It replaces the path switches of srv_cnf.go, srv_get.go, prx_get.go and
// app_get.go.
type ServiceLayout struct {
	Datadir       string
	Confdir       string
	Basedir       string
	ClientBasedir string
	Binary        string
	Socket        string
	BindAddress   string
	Domain        string
}

// NodeInventory lists what the orchestrator runs on.
type NodeInventory interface {
	Nodes() ([]Agent, error)
	// Storages lists the storage an orchestrator offers: the OpenSVC pools, the Kubernetes
	// storage classes.
	Storages() ([]Storage, error)
	NodeStats() ([]NodeStats, error)
}

// Storage is one storage an orchestrator offers. The fields are those the two existing API
// endpoints return (the OpenSVC pool info, the Kubernetes storage class name).
type Storage struct {
	Name         string   `json:"name"`
	Type         string   `json:"type"` // "pool" (OpenSVC), "storageclass" (Kubernetes)
	Shared       bool     `json:"shared"`
	Capabilities []string `json:"capabilities"`
}

// NodeStats is the per-node usage an orchestrator reports; OpenSVC is the only producer today.
type NodeStats = opensvc.DaemonNodeStats

// DatabaseOrchestrator drives one database service.
type DatabaseOrchestrator interface {
	ProvisionDatabaseService(server *ServerMonitor) error
	UnprovisionDatabaseService(server *ServerMonitor) error
	StartDatabaseService(server *ServerMonitor) error
	StopDatabaseService(server *ServerMonitor) error
	// RestartDatabaseService is the backend's own restart (an atomic restart with a resource
	// id, a pod replacement). ErrOrchestratorNotSupported: the caller runs stop, wait, start.
	RestartDatabaseService(server *ServerMonitor, node string, rid string) error
	FreezeDatabaseService(server *ServerMonitor) error
	UnfreezeDatabaseService(server *ServerMonitor) error
	// UpdateDatabaseServiceConfig pushes the image and its pull policy.
	UpdateDatabaseServiceConfig(server *ServerMonitor, forcePull bool) error
	// RefreshDatabaseServiceDefinition re-renders and pushes the whole service definition
	// (image, resources, run args, env, volumes), #1775. keepImage keeps the image the
	// service runs, whatever prov-db-image says (a restart never changes the version).
	RefreshDatabaseServiceDefinition(server *ServerMonitor, keepImage bool) error
	// UpgradeDatabaseService is the backend's own upgrade (the on-premise script).
	// ErrOrchestratorNotSupported: the caller runs the two-phase pull.
	UpgradeDatabaseService(server *ServerMonitor) error
	// DatabaseServiceDefinition is the definition as the backend holds it.
	DatabaseServiceDefinition(server *ServerMonitor) ([]byte, error)
	// RenderDatabaseServiceDefinition renders the definition the backend would receive,
	// without pushing it: the check a reprovision runs before it destroys a server.
	// ErrOrchestratorNotSupported: the backend has no definition to render.
	RenderDatabaseServiceDefinition(server *ServerMonitor) error
	// DatabaseServiceImage is the image the service runs today.
	DatabaseServiceImage(server *ServerMonitor) (string, error)
	DatabaseWorkingNode(server *ServerMonitor) (string, error)
	AbortDatabaseService(server *ServerMonitor) error
	ClearDatabaseInstanceState(server *ServerMonitor, node string) error
	// RemoveDatabaseBootstrapOption removes from the server's service definition the start
	// option that bootstraps a new cluster (Galera's --wsrep_new_cluster), once the cluster runs
	// without it (#2636): the next start of the service, whoever runs it, joins. Nothing
	// restarts. No such option in the definition: nothing is written.
	// ErrOrchestratorNotSupported: the backend writes no bootstrap option in a definition (the
	// empty member list of the rendered configuration is the bootstrap, rendered again at each
	// start), or not where this version of its API is covered (OpenSVC v2: a per-pod section).
	RemoveDatabaseBootstrapOption(server *ServerMonitor) error
	// ArmDatabaseResourceCap marks the server for the live apply of its container's resource cap
	// once it is up (a provision, a start, a restart): the backend applies the cap only on such an
	// update (OpenSVC's pg update of the PG slice). ErrOrchestratorNotSupported: the cap is in the
	// definition and applied with it.
	ArmDatabaseResourceCap(server *ServerMonitor) error
	// ApplyDatabaseResourceCap runs, at each refresh of a connected server, the cap armed by
	// ArmDatabaseResourceCap and the periodic reconciliation of the cap with prov-db-*, off the
	// tick. ErrOrchestratorNotSupported: nothing to apply.
	ApplyDatabaseResourceCap(server *ServerMonitor) error
	// PrepareTestDatabase prepares a provisioned database for the test bootstrap (prov.go,
	// test mode): the jobs table of a backend whose jobs read it. ErrOrchestratorNotSupported:
	// nothing to prepare.
	PrepareTestDatabase(server *ServerMonitor) error
	// DatabaseResizer is the live resource resizer of the cluster's databases.
	// ErrOrchestratorNotSupported: no live resize, a restart applies the new size.
	DatabaseResizer() (ResourceResizer, error)
	// ResizeDatabaseCPU moves the container's cpu cap live after the cpu tuning of the database
	// (ResizeDynamicResources); the error says what failed, the cap unchanged.
	// ErrOrchestratorNotSupported: the container's cpu is not moved live.
	ResizeDatabaseCPU(server *ServerMonitor, grow bool) error
	// PushDatabaseServiceDefinition pushes the definition rendered now, inert until the service
	// restarts: the step a rolling upgrade runs on every node before the restarts
	// (DefinitionPushedBeforeRestart). ErrOrchestratorNotSupported: no such push.
	PushDatabaseServiceDefinition(server *ServerMonitor) error
	// RunsJobsContainer: the database services run a jobs container that logs in to
	// replication-manager at each run (cluster_sec_job_login.go). False: no such container.
	RunsJobsContainer() bool
	// ApplyDatabaseTagDefaults adjusts the cluster's database tags to what the backend can run,
	// once at the cluster's initialization. ErrOrchestratorNotSupported: the tags stay.
	ApplyDatabaseTagDefaults() error
	// FreeServicePort is a free TCP port on the host the services of the cluster run on, for a
	// service a plan adds (SetServicePlan). ErrOrchestratorNotSupported: the backend places the
	// services itself.
	FreeServicePort() (string, error)
	// ServiceDomain is the DNS domain the services of the cluster named clusterName resolve in,
	// with its leading dot, "" for none. ErrOrchestratorNotSupported: the backend gives the
	// services no domain of its own (the host domain may, GetDomain).
	ServiceDomain(clusterName string) (string, error)
}

// ProxyOrchestrator drives one proxy service.
type ProxyOrchestrator interface {
	ProvisionProxyService(prx DatabaseProxy) error
	UnprovisionProxyService(prx DatabaseProxy) error
	StartProxyService(prx DatabaseProxy) error
	StopProxyService(prx DatabaseProxy) error
	RefreshProxyServiceDefinition(prx DatabaseProxy) error
	ProxyWorkingNode(prx DatabaseProxy) (string, error)
	// RefreshProxyWorkingAgent sets the proxy's working agent to the node the backend runs its
	// service on. ErrOrchestratorNotSupported: the backend does not tell.
	RefreshProxyWorkingAgent(proxy *Proxy) error
	AbortProxyService(prx DatabaseProxy) error
	ClearProxyInstanceState(prx DatabaseProxy, node string) error
}

// AppOrchestrator drives one app service.
type AppOrchestrator interface {
	ProvisionAppService(app *App) error
	UnprovisionAppService(app *App) error
	StartAppService(app *App, node string) error
	StopAppService(app *App, node string) error
	RestartAppService(app *App, node string, rid string) error
	// UpdateAppConfig pushes the variable maps and secrets without a restart.
	UpdateAppConfig(app *App) error
	// AppConfigCurrent tells whether the variable maps the orchestrator holds for the app are the
	// ones repman renders now (appMapsDigest), read from the orchestrator, never from repman's memory.
	AppConfigCurrent(app *App) (bool, error)
	// RefreshAppServiceDefinition re-renders and pushes the whole definition without a restart.
	RefreshAppServiceDefinition(app *App) error
	ProvisionAppRoutes(app *App) error
	WithdrawAppRoutes(app *App) error
	AbortAppService(app *App) error
	ClearAppInstanceState(app *App, node string) error
	// AppInstanceNodes lists the nodes that run an instance of the app, so an action acts on
	// one instance at a time (OpenSVC v3). ErrOrchestratorNotSupported: the app is acted on
	// as a whole service.
	AppInstanceNodes(app *App) ([]string, error)
	// AppServiceStopped reads the orchestrator's observed state of the app (the instance on
	// node, every instance when node is "", ALL or *): stopped when no instance runs and none
	// is still in its stop. detail says what was read, for the logs and the action state. An
	// error is a stop the orchestrator reports failed, or a read that failed;
	// ErrOrchestratorNotSupported: the orchestrator does not tell, the app's monitor state
	// decides.
	AppServiceStopped(app *App, node string) (stopped bool, detail string, err error)
	// ReloadAppService makes the running app reload its configuration (its template's
	// APP_RELOAD_COMMAND, the step a live resize ends with), on each of its instances.
	ReloadAppService(app *App) error
	// AppResourceCap is the container cap the app's service runs under, read from the backend
	// (its definition), never remembered: memory in MB, cpu in percent of one core.
	// ErrOrchestratorNotSupported: the backend does not tell.
	AppResourceCap(app *App) (memMB int, cpuPct int, err error)
	// ApplyAppResourceCap runs, at a refresh that sees the app running, the cap armed at its
	// start (OpenSVC's pg update of the PG slice), off the refresh. ErrOrchestratorNotSupported:
	// nothing to apply.
	ApplyAppResourceCap(app *App) error
	// AppConfigKey reads the config key of the app's service. ErrOrchestratorNotSupported: the
	// backend keeps no config key for a service.
	AppConfigKey(app *App, key string) ([]byte, error)
	// SetAppConfigKey creates or updates the config key of the app's service.
	// ErrOrchestratorNotSupported: the backend keeps no config key for a service.
	SetAppConfigKey(app *App, key string, value string) error
	// WithdrawDroppedApp removes what a dropped app left on the backend: its gateway routes and
	// the managed DNS names of its routes (cluster_del.go). ErrOrchestratorNotSupported: nothing
	// was left.
	WithdrawDroppedApp(app *App, appcnf *config.AppConfig) error
}

// SecretOrchestrator is the shared secret the services of a cluster read.
type SecretOrchestrator interface {
	// SecretStore is the cluster's secret as a copy sink (store_orchestrator.go). Never nil: a
	// backend without a shared secret returns a writer whose every method returns
	// ErrOrchestratorNotSupported.
	SecretStore() orchestratorStore
	// ServerSecretStore is a server credential store of plugin (ServerOrchestratorStore) in
	// namespace; errServerStoreOrchestrator when plugin is another backend's.
	ServerSecretStore(plugin string, namespace string) (credstore.StoreWriter, error)
	InitCredentials() []initCredential
	RotateDatabasePassword(password string) error
	UnprovisionSecret() error
	// FollowAdminPassword copies a changed admin API password to the key the init containers
	// log in with (cluster_user_rotate.go). ErrOrchestratorNotSupported: no such key.
	FollowAdminPassword(password string) error
	// WriteClusterConfigKey writes a key of the cluster's own configuration object, which every
	// service of the cluster reads (bootstrap_dr.go). ErrOrchestratorNotSupported: no such object.
	WriteClusterConfigKey(key string, value string) error
	// CheckDatabaseSecret checks, at each tick of the active monitor, that the cluster's secret
	// holds the current database password, and writes it again while it is behind (WARN0275),
	// in the background. ErrOrchestratorNotSupported: no such check, the drift state is cleared.
	CheckDatabaseSecret() error
}

// TerminalOrchestrator opens a shell on a service: in its container, or on its host.
type TerminalOrchestrator interface {
	TerminalCommand(req TerminalRequest) (TerminalCommand, error)
	// DefaultContainer is the container a shell opens in when the request names none.
	DefaultContainer(target TerminalTarget) (string, bool)
}

// TerminalTarget is the kind of service a terminal session opens on. The values are the
// ones server/server_tty.go routes on.
type TerminalTarget string

const (
	TerminalTargetServer TerminalTarget = "server"
	TerminalTargetProxy  TerminalTarget = "proxy"
	TerminalTargetApp    TerminalTarget = "app"
)

// TerminalRequest names the service a shell opens on.
type TerminalRequest struct {
	Target      TerminalTarget
	Host        string // the service's host, for a shell on the host (SSH)
	ServiceName string // the orchestrator's service name, for a shell in the container
	Agent       string // the node the service runs on, when known
	RID         string // the container resource; empty for DefaultContainer
}

// TerminalCommand is how the shell is reached: a URL served by the orchestrator (a shell in
// the container), or an SSH login on the host. The fields a backend does not use stay empty.
type TerminalCommand struct {
	URL      string
	Node     string
	Version  string
	Host     string
	Port     string
	Username string
	Password string
	Key      string
}

// HostOrchestrator is the host under a database server or a proxy (its VM), for a backend that
// drives a hypervisor (design section 10.4). The other backends answer
// ErrOrchestratorNotSupported. The service on the host stays the DatabaseOrchestrator's (the
// ProxyOrchestrator's): a host backend owns the machine and nothing inside it. Each method
// returns once the hypervisor reports the action done, bounded by prov-db-host-reboot-timeout.
// The power and status methods act on database servers (the rolling upgrade's host step); the
// creation and destruction on both kinds (HostTarget).
type HostOrchestrator interface {
	// StopHost shuts the VM down cleanly (never a hard power-off: the guest holds a database).
	StopHost(server *ServerMonitor) error
	StartHost(server *ServerMonitor) error
	// RebootHost reboots the VM: a clean shutdown, then a start.
	RebootHost(server *ServerMonitor) error
	HostStatus(server *ServerMonitor) (HostStatus, error)
	// ProvisionHost creates the VM of a database server or a proxy that has none, from the
	// backend's template (prov-db-host-template, prov-proxy-host-template), before its service
	// is provisioned in it; nil when there is nothing to create (no template set, the service
	// already has a VM).
	ProvisionHost(target HostTarget) error
	// UnprovisionHost destroys the VM of a database server or a proxy after its service is
	// unprovisioned, only when the backend created it; a VM it did not create is kept.
	UnprovisionHost(target HostTarget) error
}

// HostStatus is what the hypervisor says of the VM under a server.
type HostStatus struct {
	Node   string        `json:"node"` // the hypervisor node the VM runs on
	VMID   string        `json:"vmid"`
	State  string        `json:"state"` // "running", "stopped", "paused", "unknown"
	Uptime time.Duration `json:"-"`     // the API serves it in seconds (handlerMuxServerHostStatus)
}

// ErrOrchestratorNotSupported: the orchestrator has no such operation (a freeze on
// Kubernetes, an app service on on-premise, a shared secret on localhost). Returned, never
// nil: the caller decides between its generic path, a refusal to the user (HTTP 501), or a
// state. Wrapped with the operation and the orchestrator: errors.Is tests it.
var ErrOrchestratorNotSupported = errors.New("operation not supported by this orchestrator")

// notSupported is the error every unsupported method returns.
func notSupported(op string, orch OrchestratorInfo) error {
	return fmt.Errorf("%w: %s on %s (%s)", ErrOrchestratorNotSupported, op, orch.Name(), orch.Type())
}
