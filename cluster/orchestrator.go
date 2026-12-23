// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"

	"github.com/signal18/replication-manager/config/credstore"
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/plugins/orchestrators"
)

// The contract's value types live in the orchestrator family package (plugins/orchestrators),
// which the backend packages import without importing the cluster; the cluster keeps their names
// (aliases: the same types, the same JSON). ORCHESTRATOR_INTERFACE.md section 17.
type (
	ServiceInstance    = orchestrators.ServiceInstance
	OrchestratorTraits = orchestrators.OrchestratorTraits
	ServiceLayout      = orchestrators.ServiceLayout
	Storage            = orchestrators.Storage
	TerminalTarget     = orchestrators.TerminalTarget
	TerminalRequest    = orchestrators.TerminalRequest
	TerminalCommand    = orchestrators.TerminalCommand
	HostStatus         = orchestrators.HostStatus
)

const (
	TerminalTargetServer = orchestrators.TerminalTargetServer
	TerminalTargetProxy  = orchestrators.TerminalTargetProxy
	TerminalTargetApp    = orchestrators.TerminalTargetApp
)

// ErrOrchestratorNotSupported: the orchestrator has no such operation, returned wrapped, never
// nil (orchestrators.ErrOrchestratorNotSupported): errors.Is tests it.
var ErrOrchestratorNotSupported = orchestrators.ErrOrchestratorNotSupported

// Orchestrator drives the services of a cluster on one infrastructure: it creates, starts,
// stops and removes the database, proxy and app services, holds the shared secret the
// services read, and knows the nodes they run on. One value per orchestrator (today the
// one synthesized from the cluster's prov-orchestrator and its flat keys, see
// newOrchestratorList); the cluster's servers resolve to one of them (cluster.orchestrator).
//
// Every method is synchronous and returns its error. The service methods take the identity
// description of the service (describeServiceIdentity and its siblings), which the backend
// resolves to the service through the cluster (serviceOf, orchestrator_service.go). A facet whose concept does not exist
// on a backend returns ErrOrchestratorNotSupported, never nil. The orchestration itself
// (the fan-out, the cookies, the failover state, provisioningMutex, the client script hooks
// of prov_scripts.go) stays in prov.go and calls these methods; it is not in the interface.
// Design: doc/implementation/cluster/ORCHESTRATOR_INTERFACE.md (#333, #338, #1775).
type Orchestrator interface {
	OrchestratorInfo
	NodeInventory
	// a service, whatever its kind (database, proxy, app, the host under one), and the named
	// leftovers of section 8 of SERVICE_DESCRIPTION.md
	orchestrators.Service
	orchestrators.Upgrader
	orchestrators.TestDatabasePreparer
	orchestrators.InstanceReads
	orchestrators.ConfigMaps
	orchestrators.ResourceCaps
	orchestrators.AppRoutes
	orchestrators.HostStatusReader
	orchestrators.Terminal
	DatabaseBackend
	SecretOrchestrator
}

// DatabaseBackend are the backend-level facts and loops of the cluster's databases that take no
// service: the common code's loops over Service they become (section 8) are left for later.
type DatabaseBackend interface {
	// DatabaseResizer is the live resource resizer of the cluster's databases.
	// ErrOrchestratorNotSupported: no live resize, a restart applies the new size.
	DatabaseResizer() (ResourceResizer, error)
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

// NodeInventory lists what the orchestrator runs on.
type NodeInventory interface {
	Nodes() ([]Agent, error)
	// Storages lists the storage an orchestrator offers: the OpenSVC pools, the Kubernetes
	// storage classes.
	Storages() ([]Storage, error)
	NodeStats() ([]NodeStats, error)
	// ScrapeResourceSensors measures the apps and proxies of the cluster from the backend's own
	// metrics and records the readings (the compute sensor). ErrOrchestratorNotSupported: the
	// backend gives none.
	ScrapeResourceSensors() error
}

// NodeStats is the per-node usage an orchestrator reports; OpenSVC is the only producer today.
type NodeStats = opensvc.DaemonNodeStats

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
type TerminalOrchestrator = orchestrators.Terminal

// notSupported is the error every unsupported method returns.
func notSupported(op string, orch OrchestratorInfo) error {
	return fmt.Errorf("%w: %s on %s (%s)", ErrOrchestratorNotSupported, op, orch.Name(), orch.Type())
}
