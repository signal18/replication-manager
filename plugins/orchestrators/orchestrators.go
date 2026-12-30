// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package orchestrators is the family of the orchestrator plugins: the contract every
// backend under plugins/orchestrators/<name> speaks, and the view of the cluster a backend
// gets. A backend package imports this package (and config, and its own client library),
// never the cluster package: the cluster imports the backends, so the compiler refuses a
// backend that reaches into the cluster's internals (an import cycle).
//
// Today the package holds the contract's value types (moved from the cluster package, which
// keeps aliases of the same names) and the narrow interfaces the moved backends use. The
// Orchestrator interface itself stays in the cluster package until its methods no longer take
// the cluster's own types (*ServerMonitor, DatabaseProxy, *App): each moved backend is wired
// to it by a thin adapter in cluster/orchestrator_<name>.go, the only file that imports the
// backend package. Design: doc/implementation/cluster/ORCHESTRATOR_INTERFACE.md section 17.
package orchestrators

import (
	"errors"
	"strings"
	"time"
)

// ErrOrchestratorNotSupported: the orchestrator has no such operation (a freeze on
// Kubernetes, an app service on on-premise, a shared secret on localhost). Returned, never
// nil: the caller decides between its generic path, a refusal to the user (HTTP 501), or a
// state. Wrapped with the operation and the orchestrator: errors.Is tests it.
var ErrOrchestratorNotSupported = errors.New("operation not supported by this orchestrator")

// ErrOrchestratorRefused: the infrastructure refuses the operation for good (a credential, a
// privilege, no such machine): retrying cannot change the answer, a wait stops at once. The
// script contract's exit 4. Wrapped with the failure: errors.Is tests it.
var ErrOrchestratorRefused = errors.New("refused by the infrastructure")

// Host is the cluster as every backend sees it.
type Host interface {
	// Log writes a line of the orchestrator module (config.ConstLogModOrchestrator) at level
	// (config.LvlInfo, LvlWarn, LvlErr...), under the cluster's verbosity.
	Log(level string, format string, args ...interface{})
}

// Database is a database server as a backend sees it.
type Database interface {
	GetName() string
	GetHost() string
	GetURL() string
	// GetSshEnv is the environment a script on the server's host gets (its secrets included:
	// it is written to a shell's input, never logged).
	GetSshEnv() string
	SetWaitStartCookie() error
	// Shutdown stops the database with a SQL SHUTDOWN (WAIT FOR ALL SLAVES on a MariaDB master).
	Shutdown() error
	// PrepareScriptUpgrade runs on the live connection what an upgrade script does not do
	// before its own stop: innodb_fast_shutdown=0, and SHUTDOWN WAIT FOR ALL SLAVES on a
	// MariaDB master. Each failure is logged, never returned.
	PrepareScriptUpgrade()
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
	AppServices                   bool `json:"appServices"`                   // the backend runs an app's service (provision, start, stop, restart, unprovision); without it these actions are refused (APPERR027): orchestrator_service.go RefuseAppAction
	RunsInPartition               bool `json:"runsInPartition"`               // each service runs in its own partition: it binds its host's address and keeps its data and configuration under the partition's directory (srv_cnf.go, srv_get.go, prx_get.go, app_get.go)
	// Delivery is how the backend brings a product onto where the service runs: the delivery
	// artefact the configurator selects for it (configurator.SelectDelivery). Empty: not said, the
	// database tags decide as on-premise.
	Delivery DeliveryKind `json:"delivery"`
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

// Storage is one storage an orchestrator offers. The fields are those the two existing API
// endpoints return (the OpenSVC pool info, the Kubernetes storage class name).
type Storage struct {
	Name         string   `json:"name"`
	Type         string   `json:"type"` // "pool" (OpenSVC), "storageclass" (Kubernetes)
	Shared       bool     `json:"shared"`
	Capabilities []string `json:"capabilities"`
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

// HostStatus is what the hypervisor says of the VM under a server.
type HostStatus struct {
	Node   string        `json:"node"` // the hypervisor node the VM runs on
	VMID   string        `json:"vmid"`
	State  string        `json:"state"` // "running", "stopped", "paused", "unknown"
	Uptime time.Duration `json:"-"`     // the API serves it in seconds (handlerMuxServerHostStatus)
}
