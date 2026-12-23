// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package orchestrators

import (
	"fmt"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/credstore"
)

// The orchestrator interface has two levels and nothing per kind
// (doc/implementation/cluster/SERVICE_DESCRIPTION.md section 8): a Service, whatever its kind,
// and the cluster's Namespace. Every method takes the plain-data description; a kind-specific
// need is a field of the description, never a method per kind. A backend may still do different
// things per kind (a dispatch on d.Kind inside it). An operation a backend does not have answers
// ErrOrchestratorNotSupported, wrapped, never nil.
//
// How a backend reaches the service's handle (the values it asks lazily, the cookies, the
// render of its definition): through its seam, a resolver the cluster gives it at its
// construction, from the description's Kind and ID; never through a method argument.

// RefreshScope is what a Refresh pushes.
type RefreshScope string

const (
	// RefreshDefinition: the whole definition, re-rendered and pushed (image, resources, run
	// args, env, volumes).
	RefreshDefinition RefreshScope = ""
	// RefreshImage: the image and its pull policy only.
	RefreshImage RefreshScope = "image"
	// RefreshConfig: the variable maps and secrets of the service, then its definition where the
	// backend refreshes it with them, without a restart.
	RefreshConfig RefreshScope = "config"
	// RefreshBootstrapOption: the start option that bootstraps a new cluster (Galera's
	// --wsrep_new_cluster) removed from the definition, once the cluster runs without it: the next
	// start, whoever runs it, joins. Nothing restarts; no such option, nothing is written.
	RefreshBootstrapOption RefreshScope = "bootstrap-option"
)

// Refresh is how a definition is pushed to a service (Service.Refresh).
type Refresh struct {
	Scope RefreshScope
	// Inert: the definition rendered now is pushed, inert until the service restarts (the step a
	// rolling upgrade runs on every node before its restarts); otherwise applied live.
	Inert bool
	// ForcePull: the image is pulled at each start (RefreshImage).
	ForcePull bool
	// KeepImage: the service keeps the image it runs, whatever the catalogue says (a restart never
	// changes the version). The backend reads the running image where it has it (the OpenSVC
	// service configuration, the live Kubernetes Deployment), as it did before the interface took
	// the description: reading it in the common code would add or move an orchestrator call.
	KeepImage bool
}

// Service is one service, whatever its kind: a database server, a proxy, an app, or the host
// (VM) under a database server or a proxy (KindHost, a VM backend's half of the service).
type Service interface {
	// Provision creates where the service runs: a container service, a VM and its packages, a
	// SlapOS instance; nothing on a host that exists (on-premise).
	Provision(d ServiceDescription) error
	Unprovision(d ServiceDescription) error
	// Start and Stop act on node when one is given (an app's instance), else where it runs.
	Start(d ServiceDescription, node string) error
	Stop(d ServiceDescription, node string) error
	// Restart is the backend's own restart (an atomic restart with a resource id, a pod
	// replacement, a reboot of a host); rid "": the whole service.
	// ErrOrchestratorNotSupported: the caller runs stop, wait, start.
	Restart(d ServiceDescription, node, rid string) error
	Freeze(d ServiceDescription) error
	Unfreeze(d ServiceDescription) error
	Abort(d ServiceDescription) error
	ClearInstanceState(d ServiceDescription, node string) error
	// Refresh pushes the definition (live, inert until restart, the image only, the config maps).
	Refresh(d ServiceDescription, how Refresh) error
	// Definition is the live definition and the one the backend would receive now, without
	// pushing it: the check a reprovision runs before it destroys a server.
	// ErrOrchestratorNotSupported: the backend has no definition to render.
	Definition(d ServiceDescription) (live []byte, rendered []byte, err error)
	// Instances is each instance of the service as the orchestrator observes it now. None: the
	// service does not exist there. ErrOrchestratorNotSupported: the orchestrator does not tell.
	Instances(d ServiceDescription) ([]ServiceInstance, error)
	// Resize applies the description's Resources live. ErrOrchestratorNotSupported: no live
	// resize, a restart applies the new size.
	Resize(d ServiceDescription) error
	// Reload makes the running service reload its configuration, on each of its instances.
	Reload(d ServiceDescription) error
	// ConfigKey and SetConfigKey read and write a config key of the service.
	// ErrOrchestratorNotSupported: the backend keeps no config key for a service.
	ConfigKey(d ServiceDescription, key string) ([]byte, error)
	SetConfigKey(d ServiceDescription, key, value string) error
}

// NamespaceDescription is the cluster's namespace as a backend sees it.
type NamespaceDescription struct {
	// Name is the namespace: the cluster's name, or the one of the cluster a domain is asked for.
	Name string
	// Plugin is the credential store plugin of a server-level store (the server's own secret,
	// config.ConstSecretKvPlugin*), "" for the cluster's shared secret.
	Plugin string
}

// Namespace is the cluster's namespace: created once, holds the secrets the services read, and
// the access.
type Namespace interface {
	// CreateNamespace creates the namespace, its maps and its access rules.
	CreateNamespace(n NamespaceDescription) error
	// RemoveNamespace removes what the namespace holds for the cluster (its shared secret).
	RemoveNamespace(n NamespaceDescription) error
	// Secrets is the namespace's secret as a store writer: the cluster's shared secret (never
	// nil: a backend without one returns a writer whose every method answers
	// ErrOrchestratorNotSupported), or a server-level store of n.Plugin.
	Secrets(n NamespaceDescription) (credstore.StoreWriter, error)
	// FreePort is a free TCP port on the host the services run on, for a service a plan adds.
	// ErrOrchestratorNotSupported: the backend places the services itself.
	FreePort(n NamespaceDescription) (string, error)
	// Domain is the DNS domain the services of n resolve in, with its leading dot, "" for none.
	// ErrOrchestratorNotSupported: the backend gives the services no domain of its own.
	Domain(n NamespaceDescription) (string, error)
}

// The named leftovers of section 8: operations that are not (yet) a Service or a Namespace
// method, kept beside them as small interfaces, each with its reason.

// Upgrader is the backend's own upgrade of a service on its host (the on-premise upgrade
// script): a service action with no container equivalent. ErrOrchestratorNotSupported: the
// common code loops (refresh with the new image, restart).
type Upgrader interface {
	Upgrade(d ServiceDescription) error
}

// TestDatabasePreparer prepares a provisioned database for the test bootstrap (the jobs table
// of a backend whose jobs read it), until the test bootstrap reads it from the description.
type TestDatabasePreparer interface {
	PrepareTestDatabase(d ServiceDescription) error
}

// AppRoutes writes into another service (the gateway's HAProxy fragments and DNS): a leftover
// of the OpenSVC backend until it is common code over that service's SetConfigKey.
type AppRoutes interface {
	ProvisionRoutes(d ServiceDescription) error
	WithdrawRoutes(d ServiceDescription) error
	// WithdrawDropped removes what a dropped app left: its gateway routes and the managed DNS
	// names of the routes of its last configuration.
	WithdrawDropped(d ServiceDescription, appcnf *config.AppConfig) error
}

// Terminal opens a shell on a service: the login of a terminal, not a service action.
type Terminal interface {
	TerminalCommand(req TerminalRequest) (TerminalCommand, error)
	// DefaultContainer is the container a shell opens in when the request names none.
	DefaultContainer(target TerminalTarget) (string, bool)
}

// InstanceReads are the reads of where a service runs that are not Instances: each reads
// another orchestrator endpoint than Instances (or sets the service's working node as it
// reads it), so folding them into the common code over Instances would change the calls.
type InstanceReads interface {
	// WorkingNode sets the service's working node to the node the orchestrator runs it on and
	// returns it. ErrOrchestratorNotSupported: the backend does not tell.
	WorkingNode(d ServiceDescription) (string, error)
	// InstanceNodes lists the nodes that run an instance of the service, so an action acts on
	// one instance at a time. ErrOrchestratorNotSupported: it is acted on as a whole.
	InstanceNodes(d ServiceDescription) ([]string, error)
	// RunningImage is the image the service runs today.
	RunningImage(d ServiceDescription) (string, error)
}

// ConfigMaps tells whether the variable maps the orchestrator holds for a service are the ones
// the common code renders now (their digest), read from the orchestrator, never from memory: the
// backend reads its own maps object, not a config key of the service.
type ConfigMaps interface {
	ConfigCurrent(d ServiceDescription) (bool, error)
}

// ResourceCaps are the cap steps around a start that the backend keeps for itself: the arm
// flag, the armed apply with its periodic reconciliation (OpenSVC's pg update of the PG slice,
// run off the tick with its own in-flight and attempt bounds), and the read of the cap applied.
type ResourceCaps interface {
	// ArmResourceCap marks the service for the live apply of its cap once it is up.
	// ErrOrchestratorNotSupported: the cap is in the definition and applied with it.
	ArmResourceCap(d ServiceDescription) error
	// ApplyResourceCap runs, at a refresh that sees the service running, the armed cap and the
	// periodic reconciliation, off the refresh. ErrOrchestratorNotSupported: nothing to apply.
	ApplyResourceCap(d ServiceDescription) error
	// ResourceCap is the cap the service runs under, read from the backend: memory in MB, cpu in
	// percent of one core. ErrOrchestratorNotSupported: the backend does not tell.
	ResourceCap(d ServiceDescription) (memMB int, cpuPct int, err error)
}

// HostStatusReader is what the hypervisor says of the VM under a service (KindHost). Kept beside
// Instances: the API serves its VM id and uptime, which an instance does not carry.
type HostStatusReader interface {
	HostStatus(d ServiceDescription) (HostStatus, error)
}

// AllNodes: node names every instance ("", ALL or *).
func AllNodes(node string) bool {
	return node == "" || strings.ToUpper(node) == "ALL" || node == "*"
}

// InstancesStopped judges the instances of a service (the one on node, every one when node is
// "", ALL or *): stopped when none is available (avail up, warn or stdby up) and none is in an
// action (a monitor state ending in "ing": stopping, shutting, starting...). An instance whose
// stop failed is not stopped: the wait reports it at its deadline. No instance (none on that
// node) is stopped. detail lists what was read.
func InstancesStopped(instances []ServiceInstance, node string) (bool, string, error) {
	all := AllNodes(node)
	stopped := true
	parts := []string{}
	for _, st := range instances {
		if !all && !strings.EqualFold(st.Node, node) {
			continue
		}
		avail, mon := st.Avail, st.MonitorState
		parts = append(parts, fmt.Sprintf("%s avail %q monitor %q", st.Node, avail, mon))
		switch {
		case strings.HasSuffix(mon, "ing"), strings.HasSuffix(mon, "failed"):
			stopped = false
		case avail == "up", avail == "warn", avail == "stdby up":
			stopped = false
		}
	}
	if len(parts) == 0 {
		return true, "no instance", nil
	}
	return stopped, strings.Join(parts, ", "), nil
}
