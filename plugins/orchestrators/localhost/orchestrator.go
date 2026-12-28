// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package localhost

import (
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
)

// Orchestrator is the localhost backend as the cluster's orchestrator: it implements
// orchestrators.Service itself (doc/implementation/cluster/SERVICE_DESCRIPTION.md section 8), and
// answers what it does not do through the cluster's not-supported answers (the embedded
// Fallback). A database server is a mysqld process of the monitor's host (Backend); a proxy runs
// its own process (Process). The database stop is the SQL shutdown prov.go always ran for a
// localhost server: the unprovision stops the server's replication link first; switching the
// stop to it changes a stop path, so it waits for its own decision (design 1.1).
type Orchestrator struct {
	orchestrators.Fallback
	seam Seam
}

var (
	_ orchestrators.Service   = (*Orchestrator)(nil)
	_ orchestrators.Namespace = (*Orchestrator)(nil)
	_ orchestrators.Fallback  = (*Orchestrator)(nil)
)

// Seam is what the cluster gives the backend at its construction: its settings (copied at each
// call), the logger, the not-supported answers and the resolvers of a description to the
// service's handle.
type Seam struct {
	// Name is the orchestrator's configured name.
	Name string
	// Settings are the keys the backend reads, copied at each call.
	Settings func() Settings
	// Log is the orchestrator module's logger.
	Log func(level string, format string, args ...interface{})
	// Unsupported answers what the backend does not do.
	Unsupported orchestrators.Fallback
	// Database and Proxy resolve a description to the service's handle.
	Database func(d orchestrators.ServiceDescription) DatabaseHandle
	Proxy    func(d orchestrators.ServiceDescription) ProxyHandle
}

// New is the backend of one orchestrator.
func New(seam Seam) *Orchestrator { return &Orchestrator{Fallback: seam.Unsupported, seam: seam} }

// DatabaseHandle is a database server as the backend acts on it.
type DatabaseHandle interface {
	Handle
	// Describe is the server's identity description.
	Describe() orchestrators.ServiceDescription
	// Files are the server's working directory, socket, identity and login.
	Files() Database
	// Shutdown stops the server with SQL.
	Shutdown() error
}

// ProxyHandle is a proxy as the backend acts on it.
type ProxyHandle interface {
	// RenderConfig renders the proxy's configuration.
	RenderConfig()
	// Process is the proxy as a process of the monitor's host.
	Process() (Process, bool)
}

// Process is a proxy that runs as a process on the monitor's own host: it provisions,
// unprovisions, starts and stops that process itself (#2691).
type Process interface {
	ProvisionProcess() error
	UnprovisionProcess() error
	StartProcess() error
	StopProcess() error
}

// backend is the backend with the settings of now.
func (o *Orchestrator) backend() *Backend {
	return &Backend{Settings: o.seam.Settings(), Log: o.seam.Log}
}

// Name is the configured name.
func (o *Orchestrator) Name() string { return o.seam.Name }

// Type is the localhost orchestrator type.
func (o *Orchestrator) Type() string { return config.ConstOrchestratorLocalhost }

// Traits are what the localhost backend can do.
func (o *Orchestrator) Traits() orchestrators.OrchestratorTraits {
	return orchestrators.OrchestratorTraits{
		HasImage:           true,
		StartFetchesConfig: true,
		HostIsLocal:        true,
		// the processes render and apply their configuration at each start
		StartAppliesConfig: true,
		Delivery:           orchestrators.DeliveryImage,
	}
}

// Check lists the node: the monitor host itself.
func (o *Orchestrator) Check() error {
	_, err := o.Nodes()
	return err
}

// Nodes is the monitor's host itself.
func (o *Orchestrator) Nodes() ([]orchestrators.Agent, error) { return o.backend().Nodes() }

// FreePort is a free port on the monitor's host.
func (o *Orchestrator) FreePort(orchestrators.NamespaceDescription) (string, error) {
	return o.backend().FreePort()
}

// ProvisionDatabase provisions a database server (the Provision of a database); the shard
// proxy's provisioning calls it directly.
func (o *Orchestrator) ProvisionDatabase(h DatabaseHandle) error {
	return o.backend().Provision(h.Describe(), h.Files(), h)
}

// UnprovisionDatabase removes a database server (the Unprovision of a database); the shard
// proxy's unprovisioning calls it directly.
func (o *Orchestrator) UnprovisionDatabase(h DatabaseHandle) error {
	return o.backend().Unprovision(h.Describe(), h.Files(), h)
}

func (o *Orchestrator) Provision(d orchestrators.ServiceDescription) error {
	switch d.Kind {
	case orchestrators.KindDatabase:
		return o.ProvisionDatabase(o.seam.Database(d))
	case orchestrators.KindProxy:
		h := o.seam.Proxy(d)
		h.RenderConfig()
		if p, ok := h.Process(); ok {
			return p.ProvisionProcess()
		}
		return nil
	}
	return o.seam.Unsupported.Provision(d)
}

func (o *Orchestrator) Unprovision(d orchestrators.ServiceDescription) error {
	switch d.Kind {
	case orchestrators.KindDatabase:
		return o.UnprovisionDatabase(o.seam.Database(d))
	case orchestrators.KindProxy:
		if p, ok := o.seam.Proxy(d).Process(); ok {
			return p.UnprovisionProcess()
		}
		return nil
	}
	return o.seam.Unsupported.Unprovision(d)
}

func (o *Orchestrator) Start(d orchestrators.ServiceDescription, node string) error {
	switch d.Kind {
	case orchestrators.KindDatabase:
		h := o.seam.Database(d)
		return o.backend().Start(h.Describe(), h.Files(), h)
	case orchestrators.KindProxy:
		if p, ok := o.seam.Proxy(d).Process(); ok {
			p.StartProcess()
		}
		return nil
	}
	return o.seam.Unsupported.Start(d, node)
}

// Stop: a database with a SQL shutdown, as the on-premise backend does (the result of the
// shutdown is not returned, as before).
func (o *Orchestrator) Stop(d orchestrators.ServiceDescription, node string) error {
	switch d.Kind {
	case orchestrators.KindDatabase:
		o.seam.Database(d).Shutdown()
		return nil
	case orchestrators.KindProxy:
		if p, ok := o.seam.Proxy(d).Process(); ok {
			p.StopProcess()
		}
		return nil
	}
	return o.seam.Unsupported.Stop(d, node)
}
