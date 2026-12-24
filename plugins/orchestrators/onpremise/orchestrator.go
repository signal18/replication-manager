// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package onpremise

import (
	"fmt"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
)

// Orchestrator is the on-premise backend as the cluster's orchestrator: it implements
// orchestrators.Service itself (doc/implementation/cluster/SERVICE_DESCRIPTION.md section 8), and
// answers what it does not do through the cluster's not-supported answers (the embedded
// Fallback). A service is a process on an existing host of the client: a database server is
// started with the start script over SSH and stopped with a SQL shutdown; a proxy is installed,
// started and stopped as a packaged service of its host (InstalledProxy), or as the database
// server it runs on (ShardProxy). Exported, so a VM backend embeds it (VM).
type Orchestrator struct {
	orchestrators.Fallback
	seam    Seam
	backend *Backend
}

var (
	_ orchestrators.Service   = (*Orchestrator)(nil)
	_ orchestrators.Namespace = (*Orchestrator)(nil)
	_ orchestrators.Upgrader  = (*Orchestrator)(nil)
	_ orchestrators.Terminal  = (*Orchestrator)(nil)
	_ orchestrators.Fallback  = (*Orchestrator)(nil)
)

// Seam is what the cluster gives the backend at its construction: the cluster as the backend
// sees it, the not-supported answers, and the resolvers of a description to the service's
// handle.
type Seam struct {
	// Name is the orchestrator's configured name (a VM backend's, when it embeds this one).
	Name string
	// Host is the cluster as the backend sees it: the logger, the SSH login, the servers.
	Host Host
	// Unsupported answers what the backend does not do.
	Unsupported orchestrators.Fallback
	// Database and Proxy resolve a description to the service's handle.
	Database func(d orchestrators.ServiceDescription) DatabaseHandle
	Proxy    func(d orchestrators.ServiceDescription) ProxyHandle
}

// New is the backend of one orchestrator.
func New(seam Seam) *Orchestrator {
	return &Orchestrator{Fallback: seam.Unsupported, seam: seam, backend: NewBackend(seam.Host, seam.Name)}
}

// DatabaseHandle is a database server as the backend acts on it.
type DatabaseHandle interface {
	// Server is the server the scripts run on; nil for a description of no server.
	Server() orchestrators.Database
	// ProvisionVM creates the server's VM first, on a backend that drives the hosts (the
	// Provision of its host, KindHost); nil when there is nothing to create.
	ProvisionVM() error
	// ApplyConfiguration runs the configurator's step on the server's host over SSH (the
	// bootstrap script that fetches and installs the generated configuration).
	ApplyConfiguration() error
	// UnprovisionVM destroys the VM the backend created for the server, on a backend that drives
	// the hosts; nil otherwise.
	UnprovisionVM() error
}

// ProxyHandle is a proxy as the backend acts on it.
type ProxyHandle interface {
	// GetsHost: the proxy's provisioning creates its VM, on a backend that creates hosts.
	GetsHost() bool
	ProvisionVM() error
	UnprovisionVM() error
	// RenderConfig renders the proxy's configuration.
	RenderConfig()
	// Shard is the proxy as a sharding proxy, which runs on a database server of its own.
	Shard() (ShardProxy, bool)
	// Installed is the proxy as a packaged service of its host.
	Installed() (InstalledProxy, bool)
}

// InstalledProxy is a proxy installed over SSH as a packaged service of its host: its
// bootstrap, then the service provisioned, started and stopped.
type InstalledProxy interface {
	OnPremiseProvisionService() error
	OnPremiseUnprovisionService()
	OnPremiseStartService() error
	OnPremiseStopService() error
}

// ShardProxy is a sharding proxy: the database server it runs on is provisioned, started and
// stopped as a database before it bootstraps the sharding.
type ShardProxy interface {
	// NewDatabase is a new monitor of the proxy's database server, for its provisioning.
	NewDatabase() ShardDatabase
	// Database is the identity description of the database server the proxy runs on.
	Database() orchestrators.ServiceDescription
	// ShutdownDatabase stops that database server with a SQL shutdown.
	ShutdownDatabase() error
	// BootstrapSharding creates its system tables and its links to the shards.
	BootstrapSharding() error
}

// ShardDatabase is the new monitor of a sharding proxy's database server.
type ShardDatabase interface {
	// Describe is its identity description.
	Describe() orchestrators.ServiceDescription
	// Connect connects to it (its monitor's refresh).
	Connect() error
	// Attach makes it a server of the cluster.
	Attach()
	Close()
}

// Name is the configured name.
func (o *Orchestrator) Name() string { return o.backend.Name() }

// Type is the on-premise orchestrator type.
func (o *Orchestrator) Type() string { return o.backend.Type() }

// Traits are what the on-premise backend can do.
func (o *Orchestrator) Traits() orchestrators.OrchestratorTraits { return o.backend.Traits() }

// Check lists the nodes: the hosts answer on SSH when onpremise-ssh is on.
func (o *Orchestrator) Check() error {
	_, err := o.Nodes()
	return err
}

// Nodes are the database hosts with their capacity.
func (o *Orchestrator) Nodes() ([]orchestrators.Agent, error) { return o.backend.Nodes() }

func (o *Orchestrator) log(level string, format string, args ...interface{}) {
	o.seam.Host.Log(level, format, args...)
}

// Provision of a database server: its VM first on a backend that drives the hosts, then the
// configurator's step over SSH, whose result it returns (design 2.2). A proxy's provisioning:
// its VM first where it gets one, its configuration, the database server of a sharding proxy,
// the installation of a packaged one.
func (o *Orchestrator) Provision(d orchestrators.ServiceDescription) error {
	switch d.Kind {
	case orchestrators.KindDatabase:
		h := o.seam.Database(d)
		if err := h.ProvisionVM(); err != nil {
			return err
		}
		return h.ApplyConfiguration()
	case orchestrators.KindProxy:
		return o.provisionProxy(o.seam.Proxy(d))
	}
	return o.seam.Unsupported.Provision(d)
}

// provisionProxy provisions a proxy over SSH. On a backend that drives the hosts with
// prov-proxy-host-template set, the VM of a proxy the on-premise path installs is created first
// (as for a database server); a sharding proxy's database server takes the database path.
func (o *Orchestrator) provisionProxy(h ProxyHandle) error {
	if h.GetsHost() {
		if err := h.ProvisionVM(); err != nil {
			return err
		}
	}
	h.RenderConfig()

	if shard, ok := h.Shard(); ok {
		o.log(config.LvlInfo, "Bootstrap MariaDB Sharding Cluster")
		// Source name will equal to cluster name
		srv := shard.NewDatabase()
		err := srv.Connect()
		if err == nil {
			o.log(config.LvlWarn, "Can connect to requested signal18 sharding proxy")
			//that's ok a sharding proxy can be decalre in multiple cluster , should not block provisionning
			return nil
		}
		srv.Attach()
		// sends nothing: this proxy's result is its one send below (#2628); the Connect is the check
		perr := o.Provision(srv.Describe())
		if perr != nil {
			o.log(config.LvlErr, "Bootstrap MariaDB Sharding Cluster provisioning: %s", perr)
		}
		err = srv.Connect()
		if err != nil && perr != nil {
			err = fmt.Errorf("%w (its provisioning failed: %v)", err, perr)
		}
		if err != nil {
			o.log(config.LvlErr, "Bootstrap MariaDB Sharding Cluster Failed")
			return err
		}
		srv.Close()
		shard.BootstrapSharding()
	}

	// ProxySQL, HAProxy: their own installation (plugins/proxies/<name>/onpremise.go)
	if p, ok := h.Installed(); ok {
		return p.OnPremiseProvisionService()
	}
	return nil
}

// Unprovision: an on-premise host keeps its database; on a backend that drives the hosts, the
// VM it created for the server is destroyed. A proxy: its packaged service removed, then its VM
// (only a VM carrying the cluster's tag). A shard proxy's database server: an on-premise host
// keeps its database, nothing to remove.
func (o *Orchestrator) Unprovision(d orchestrators.ServiceDescription) error {
	switch d.Kind {
	case orchestrators.KindDatabase:
		return o.seam.Database(d).UnprovisionVM()
	case orchestrators.KindProxy:
		h := o.seam.Proxy(d)
		if p, ok := h.Installed(); ok {
			p.OnPremiseUnprovisionService()
		}
		if !h.GetsHost() {
			return nil
		}
		return h.UnprovisionVM()
	}
	return o.seam.Unsupported.Unprovision(d)
}

// Start: a database server with the start script; a proxy's database server, or its packaged
// service.
func (o *Orchestrator) Start(d orchestrators.ServiceDescription, node string) error {
	switch d.Kind {
	case orchestrators.KindDatabase:
		return o.backend.StartDatabase(o.seam.Database(d).Server())
	case orchestrators.KindProxy:
		h := o.seam.Proxy(d)
		var err error
		if shard, ok := h.Shard(); ok {
			err = o.Start(shard.Database(), "")
		}
		if p, ok := h.Installed(); ok {
			err = p.OnPremiseStartService()
		}
		return err
	}
	return o.seam.Unsupported.Start(d, node)
}

// Stop: a database server with a SQL shutdown; a proxy's database server, or its packaged
// service.
func (o *Orchestrator) Stop(d orchestrators.ServiceDescription, node string) error {
	switch d.Kind {
	case orchestrators.KindDatabase:
		return o.backend.StopDatabase(o.seam.Database(d).Server())
	case orchestrators.KindProxy:
		h := o.seam.Proxy(d)
		var err error
		if shard, ok := h.Shard(); ok {
			err = shard.ShutdownDatabase()
		}
		if p, ok := h.Installed(); ok {
			err = p.OnPremiseStopService()
		}
		return err
	}
	return o.seam.Unsupported.Stop(d, node)
}

// Upgrade runs the onpremise-ssh-upgrade-db-script.
func (o *Orchestrator) Upgrade(d orchestrators.ServiceDescription) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.seam.Unsupported.Upgrade(d)
	}
	return o.backend.UpgradeDatabase(o.seam.Database(d).Server())
}

// TerminalCommand is the SSH login on the service's host, as server_tty.go builds it.
func (o *Orchestrator) TerminalCommand(req orchestrators.TerminalRequest) (orchestrators.TerminalCommand, error) {
	return o.backend.TerminalCommand(req), nil
}
