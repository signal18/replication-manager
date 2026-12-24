// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package slapos

import (
	"github.com/signal18/replication-manager/plugins/orchestrators"
)

// Orchestrator is the SlapOS backend as the cluster's orchestrator: it implements
// orchestrators.Service itself (doc/implementation/cluster/SERVICE_DESCRIPTION.md section 8), and
// answers what it does not do through the cluster's not-supported answers (the embedded
// Fallback). Each action describes the service with the software release delivery and hands the
// Backend a handle of it (its cookies, the SQL shutdown). A proxy is started and stopped only.
type Orchestrator struct {
	orchestrators.Fallback
	seam    Seam
	backend *Backend
}

var (
	_ orchestrators.Service   = (*Orchestrator)(nil)
	_ orchestrators.Namespace = (*Orchestrator)(nil)
	_ orchestrators.Fallback  = (*Orchestrator)(nil)
)

// Seam is what the cluster gives the backend at its construction.
type Seam struct {
	// Name is the orchestrator's configured name.
	Name string
	// Unsupported answers what the backend does not do.
	Unsupported orchestrators.Fallback
	// Database and Proxy resolve a description to the service's handle.
	Database func(d orchestrators.ServiceDescription) Handle
	Proxy    func(d orchestrators.ServiceDescription) Handle
}

// Handle is a service as the backend acts on it: its identity description and what the
// lifecycle marks on it.
type Handle interface {
	orchestrators.ServiceHandle
	// Describe is the service's identity description.
	Describe() orchestrators.ServiceDescription
}

// NewOrchestrator is the backend of one orchestrator.
func NewOrchestrator(seam Seam) *Orchestrator {
	return &Orchestrator{Fallback: seam.Unsupported, seam: seam, backend: New(seam.Name)}
}

func (o *Orchestrator) Name() string                             { return o.backend.Name() }
func (o *Orchestrator) Type() string                             { return o.backend.Type() }
func (o *Orchestrator) Traits() orchestrators.OrchestratorTraits { return o.backend.Traits() }

// Check: the partitions are listed by SlapOS (none here), as before.
func (o *Orchestrator) Check() error {
	_, err := o.Nodes()
	return err
}

func (o *Orchestrator) Nodes() ([]orchestrators.Agent, error) { return o.backend.Nodes() }

// describe is the service's identity, delivered by a software release (section 8: what differs
// on SlapOS is the delivery).
func describe(h Handle) orchestrators.ServiceDescription {
	d := h.Describe()
	d.Delivery.Kind = orchestrators.DeliverySoftwareRelease
	return d
}

func (o *Orchestrator) Provision(d orchestrators.ServiceDescription) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.seam.Unsupported.Provision(d)
	}
	h := o.seam.Database(d)
	return o.backend.Provision(describe(h), h)
}

func (o *Orchestrator) Unprovision(d orchestrators.ServiceDescription) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.seam.Unsupported.Unprovision(d)
	}
	h := o.seam.Database(d)
	return o.backend.Unprovision(describe(h), h)
}

// handle is the handle of a database server or a proxy, false for another kind.
func (o *Orchestrator) handle(d orchestrators.ServiceDescription) (Handle, bool) {
	switch d.Kind {
	case orchestrators.KindDatabase:
		return o.seam.Database(d), true
	case orchestrators.KindProxy:
		return o.seam.Proxy(d), true
	}
	return nil, false
}

func (o *Orchestrator) Start(d orchestrators.ServiceDescription, node string) error {
	h, ok := o.handle(d)
	if !ok {
		return o.seam.Unsupported.Start(d, node)
	}
	return o.backend.Start(describe(h), h)
}

func (o *Orchestrator) Stop(d orchestrators.ServiceDescription, node string) error {
	h, ok := o.handle(d)
	if !ok {
		return o.seam.Unsupported.Stop(d, node)
	}
	return o.backend.Stop(describe(h), h)
}
