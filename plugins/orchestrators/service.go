// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package orchestrators

import "github.com/signal18/replication-manager/config"

// The service description: one plain-data description of a service (a database server, a
// proxy, an app), built by the common code at each render and never cached, which every backend
// translates into its own objects and actions (doc/implementation/cluster/SERVICE_DESCRIPTION.md).
// Nothing in it points into the cluster: values only. A kind-specific need is a field, never a
// method per kind.

// ServiceKind is what a service is.
type ServiceKind string

const (
	KindDatabase ServiceKind = "database"
	KindProxy    ServiceKind = "proxy"
	KindApp      ServiceKind = "app"
	// KindHost is the host (VM) under a database server or a proxy, for a backend that drives a
	// hypervisor: its Provision and Unprovision create and destroy the VM, its Start, Stop and
	// Restart are the VM's power actions. Guest says which service the host runs.
	KindHost ServiceKind = "host"
)

// DeliveryKind is how the product reaches the service (section 8).
type DeliveryKind string

const (
	// DeliveryNone: the product is already on the host (on-premise).
	DeliveryNone DeliveryKind = "none"
	// DeliveryImage: a container image (OpenSVC, Kubernetes).
	DeliveryImage DeliveryKind = "image"
	// DeliveryPackages: the product's repositories and packages, installed on a new VM.
	DeliveryPackages DeliveryKind = "packages"
	// DeliveryTarball: a binary package of the product, OS independent (the image catalogue's
	// tarball deploy method, the package database tag).
	DeliveryTarball DeliveryKind = "tarball"
	// DeliverySoftwareRelease: a SlapOS software release, built and deployed by SlapOS.
	DeliverySoftwareRelease DeliveryKind = "software-release"
)

// Delivery is how the product of a service reaches it: one variant per backend family.
type Delivery struct {
	Kind DeliveryKind
	// Image is the resolved image of the main container (catalogue version, the per-server
	// override a rolling restart keeps), for DeliveryImage.
	Image string
	// ForcePull: the image is pulled at each start (prov-opensvc-image-force-pull, on Kubernetes
	// the Always pull policy).
	ForcePull bool
	// SoftwareRelease and SoftwareType are the SlapOS software release URL (its version in it)
	// and the instance type requested from it, for DeliverySoftwareRelease.
	SoftwareRelease string
	SoftwareType    string
	// Packages is the bootstrap of the product on a new VM (its path under the configurator's
	// on-premise tree), for DeliveryPackages.
	Packages string
}

// Placement is where a service runs.
type Placement struct {
	// Node is the node the service runs on, or is placed on (its working agent, else its agent).
	Node string
	// Agent is the node the service was assigned at its declaration.
	Agent string
	// Agents are the agents a database service may be placed on (prov-db-agents, an engine
	// app's agents): on several, the orchestrator places it.
	Agents []string
	// Nodes are the nodes a failover service may run on, its agent first; empty for a
	// service pinned to Node.
	Nodes []string
	// Failover: one instance at a time, moved by the orchestrator when its node is lost.
	Failover bool
	// FailoverPool is the pool of a failover service's moving data volume (DRBD).
	FailoverPool string
}

// Resources are the caps of a service's main container.
type Resources struct {
	// MemoryMB is the container's memory cap (the plan's tier plus its headroom), 0 for none.
	MemoryMB int
	// CPUCores is the container's CPU cap in cores; CPUQuotaCores the same cap in logical CPUs of
	// its node (SMT), for a quota.
	CPUCores      float64
	CPUQuotaCores float64
	// DockerCPUs is the cap as docker --cpus on the service's node.
	DockerCPUs string
	// OnContainer: the caps are set on the container itself (prov-db-docker-run-args-limit);
	// otherwise on the service's slice (OpenSVC's pg) where the backend has one.
	OnContainer bool
	// CPURequestCores is the configured cores of the service (prov-db-cpu-cores), the Kubernetes
	// request; 0 when unset or not a number.
	CPURequestCores float64
	// Grow: a live resize (Service.Resize) grows the caps, which orders its steps.
	Grow bool
}

// Volume is the data volume of a service.
type Volume struct {
	// SizeGB is the volume's size in gigabytes (at least 1).
	SizeGB int
	// Pool is the pool or storage class the volume comes from.
	Pool string
	// Directories are created at the volume's root.
	Directories []string
	// User and Group own the volume.
	User  int
	Group int
}

// DatabaseService is what a database server's description adds: the facts of the engine the
// backends render, each a value the common code computed once.
type DatabaseService struct {
	// Port is the server's port.
	Port string
	// GaleraBootstrap: this render bootstraps a new Galera cluster (GaleraBootstrapCommand);
	// GaleraNameWait is the command that waits for the node's name before a Galera start, ""
	// outside Galera.
	GaleraBootstrap bool
	GaleraNameWait  string
	// Galera: the cluster is a Galera cluster (its start patches the bootstrap option and the
	// name wait of the live definition).
	Galera bool
	// Columnstore: the server runs ColumnStore (its volumes, its /dev/shm, its stop timeout).
	Columnstore bool
	// XtrabackupImage is the image the xtrabackup bundle is copied from, "" without it;
	// XtrabackupCommand the helper's shell command ("" when it could not be built: the helper
	// is then not rendered); XtrabackupPath the PATH the jobs container gets with it.
	XtrabackupImage   string
	XtrabackupCommand string
	XtrabackupPath    string
	// Engines are the engines the engines bundle fetches, nil without it; EnginesCommand the
	// bundle's shell command ("" when it could not be built: the helper is then not rendered).
	Engines        []string
	EnginesCommand string
	// RunAsUID and RunAsGID are the database process's identity when RunAsSet;
	// IdentityManaged: an identity or a volume owner is configured (the jobs run as root).
	RunAsUID        int
	RunAsGID        int
	RunAsSet        bool
	IdentityManaged bool
	// VolumeOwnerManaged: the data volume's owner (Volume.User, Volume.Group) is configured.
	VolumeOwnerManaged bool
	// MySQLImage: the image's name contains mysql (the legacy --user mysql of the container).
	MySQLImage bool
	// AutoUpgrade: the image upgrades its system tables at start (MARIADB_AUTO_UPGRADE).
	AutoUpgrade bool
	// AllocatorPreload and AllocatorArenaMax are the allocator (LD_PRELOAD, MALLOC_ARENA_MAX),
	// "" without one.
	AllocatorPreload  string
	AllocatorArenaMax string
	// ColumnstorePrimary is the host a new ColumnStore server joins, "" for none.
	ColumnstorePrimary string
	// HTTPProxyEnvironment is the proxy part of the environment line (prov-db-http-proxy), as
	// rendered for the server's node, "" without one.
	HTTPProxyEnvironment string
	// JobsKey: the cluster has a persistent jobs key, which the jobs and the init log in with.
	JobsKey bool
	// ConfigDRURL: the namespace holds the DR URL key the init container may map.
	ConfigDRURL bool
	// SensorCgroup: the jobs container gets the service's cgroup slice (monitoring-system-resources).
	SensorCgroup bool
	// ZFSFlashback: the service is a failover one on a zpool for the ZFS flashback rejoin.
	ZFSFlashback bool
	// Snapshot: the definition carries the ZFS snapshot resources (prov-db-disk-snapshot);
	// SnapshotPreferred: they are filled, on a preferred master; SnapshotKeep snapshots kept.
	Snapshot          bool
	SnapshotPreferred bool
	SnapshotKeep      int
	// EnvNode is the node the env section names (the server's assigned agent), EnvNodeErr why
	// it could not be found (the env section is then empty, as before).
	EnvNode    string
	EnvNodeErr error
}

// ProxyService is what a proxy's description adds.
type ProxyService struct {
	// Type is the proxy's type (haproxy, proxysql, maxscale, shardproxy, sphinx).
	Type string
	// Port is the proxy's admin port; WritePort, ReadWritePort and ReadPort its listeners.
	Port          string
	WritePort     int
	ReadWritePort int
	ReadPort      int
	// User is the proxy's admin user.
	User string
	// Backends are the database servers it routes to (host:port, comma-separated).
	Backends string
	// Container is how it runs as a container, nil for a proxy that is not one.
	Container *ProxyContainer
	// Engines are the engines bundle's engines (the sharding proxy), EnginesImage the env
	// variable holding the image the bundle runs, EnginesCommand its shell command.
	Engines        []string
	EnginesImage   string
	EnginesCommand string
	// Task is its scheduled task, nil for none.
	Task *ProxyTask
	// Sensor: the service runs the resource sensor sidecar (monitoring-system-resources).
	Sensor bool
	// ConfigDRURL: the namespace holds the DR URL key the init container may map.
	ConfigDRURL bool
	// SingleFailover: the cluster's only proxy is placed for failover, on Placement.Nodes;
	// LegacyFailover: the zpool placement on prov-proxy-agents-failover.
	SingleFailover bool
	LegacyFailover string
}

// AppService is what an app's description adds: its configuration (plain data of the config
// package) and the values the common code computed from the cluster for it.
type AppService struct {
	Config *config.AppConfig
	// Port is the app's port; Agents its agents (comma-separated); Disk its disk size in
	// gigabytes, as a number.
	Port   string
	Agents string
	Disk   string
	// Engine: a database engine app (its priority is a database's).
	Engine bool
	// PGKeywords are the om3 pg slice keywords of its cap (a monitored engine's, or a live-resized
	// app's), none otherwise.
	PGKeywords map[string]string
	// DockerLimits: the app container carries its plan's docker cap, DockerLimitsArgs, or
	// DockerLimitsErr when the plan is not a number.
	DockerLimits     bool
	DockerLimitsArgs string
	DockerLimitsErr  error
	// DockerCommand is the parsed prov-app-docker-cmd.
	DockerCommand string
	// WalArchiveMount is the WAL archive mount of a PostgreSQL engine, "" otherwise.
	WalArchiveMount string
	// JobsScript: the engine has a jobs script; JobsMount the jobs directory's mount;
	// JobsInitCommand the client's init command.
	JobsScript      bool
	JobsMount       string
	JobsInitCommand string
	// Reload: the template has a reload command; ReloadSandboxCommand its sandboxed form.
	Reload               bool
	ReloadSandboxCommand string
	// Runtime is the sandbox runtime ("" for the node's), RuntimeErr an invalid setting; Nofile
	// the nofile ulimit of a stateful app under the node's runtime.
	Runtime    string
	RuntimeErr error
	Nofile     int
	// Sensor: the service runs the sensor sidecar; SensorScriptKey its script's key.
	Sensor             bool
	SensorScriptKey    string
	SensorStartTimeout string
	// IPv6ForwardPorts are the ports forwarded from IPv6, IPv6ForwardScript the sidecar's script.
	IPv6ForwardPorts  []string
	IPv6ForwardScript string
	// GitPassword: the git clone (by name) has a password.
	GitPassword map[string]bool
	// MemberPool is the data pool of a replicated engine member's volumes, "" otherwise.
	MemberPool string
	// PoolsErr is the error of the pool list lookup; StorageErr a git clone or an S3 mount that
	// could not be resolved.
	PoolsErr   error
	StorageErr error
	// APIAddr and ClusterName are the API address and the cluster's name its env section names.
	APIAddr     string
	ClusterName string
	// Volumes are the app's own volume objects, purged with its service.
	Volumes []string
}

// EnvVar is one variable of an environment.
type EnvVar struct {
	Name  string
	Value string
}

// ServiceDescription is one service as every backend sees it.
type ServiceDescription struct {
	Kind ServiceKind
	// Guest is the kind of the service a KindHost description's host runs (database or proxy).
	Guest ServiceKind
	// ID is the service's identifier in replication-manager, for the logs.
	ID string
	// Name is the service's own name (db1); ServiceName its name in the orchestrator
	// (namespace/kind/name for OpenSVC); Namespace the cluster's.
	Name        string
	ServiceName string
	Namespace   string
	// URL is the service's address, for the logs.
	URL      string
	Host     string
	Delivery Delivery
	// Placement, Resources and Volume: where it runs, its caps, its data.
	Placement Placement
	Resources Resources
	Volume    Volume
	// StartTimeout and StopTimeout are the containers' budgets, "" for the backend's default.
	StartTimeout string
	// Database is set for a database server, Proxy for a proxy.
	Database *DatabaseService
	Proxy    *ProxyService
	App      *AppService
}

// Cookie is a state marker of a service the common code tracks its lifecycle with.
type Cookie string

const (
	CookieProvision   Cookie = "provision"
	CookieUnprovision Cookie = "unprovision"
	CookieWaitStart   Cookie = "waitstart"
	CookieWaitStop    Cookie = "waitstop"
)

// ServiceHandle is what a backend may do to the service a description describes, besides its
// orchestrator's own calls: mark its lifecycle state, stop a database with a SQL shutdown.
type ServiceHandle interface {
	SetCookie(c Cookie)
	// Shutdown stops a database with a SQL SHUTDOWN; nothing for another kind.
	Shutdown() error
}
