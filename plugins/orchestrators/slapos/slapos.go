// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package slapos is the SlapOS orchestrator backend. What differs on SlapOS is the delivery: the
// software release SlapOS builds and deploys in each partition (the description's Delivery); the
// backend deploys nothing itself. Its service lifecycle marks the service's state (the cookies the
// common code tracks) and stops a database with a SQL shutdown. It imports no cluster package: Orchestrator
// implements the Service (orchestrator.go), and the cluster's seam (cluster/orchestrator_seam_slapos.go)
// gives it the handles of the services (doc/implementation/cluster/SERVICE_DESCRIPTION.md section 8).
package slapos

import (
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
)

// Backend is the SlapOS orchestrator of one cluster.
type Backend struct{ name string }

// New is the SlapOS backend named name.
func New(name string) *Backend { return &Backend{name: name} }

func (b *Backend) Name() string { return b.name }
func (b *Backend) Type() string { return config.ConstOrchestratorSlapOS }

func (b *Backend) Traits() orchestrators.OrchestratorTraits {
	return orchestrators.OrchestratorTraits{HasImage: true, RunsInPartition: true,
		Delivery: orchestrators.DeliverySoftwareRelease}
}

// Nodes: the partitions are SlapOS's, none is listed.
func (b *Backend) Nodes() ([]orchestrators.Agent, error) { return nil, nil }

// Provision marks the service provisioned: SlapOS deploys the partition from the software release
// of the description's delivery.
func (b *Backend) Provision(d orchestrators.ServiceDescription, h orchestrators.ServiceHandle) error {
	h.SetCookie(orchestrators.CookieProvision)
	return nil
}

// Unprovision marks the service unprovisioned.
func (b *Backend) Unprovision(d orchestrators.ServiceDescription, h orchestrators.ServiceHandle) error {
	h.SetCookie(orchestrators.CookieUnprovision)
	return nil
}

// Start marks the service waiting for its start: SlapOS restarts the partition.
func (b *Backend) Start(d orchestrators.ServiceDescription, h orchestrators.ServiceHandle) error {
	h.SetCookie(orchestrators.CookieWaitStart)
	return nil
}

// Stop stops a database with a SQL shutdown (its result is not returned, as before), and marks
// another service waiting for its stop.
func (b *Backend) Stop(d orchestrators.ServiceDescription, h orchestrators.ServiceHandle) error {
	if d.Kind == orchestrators.KindDatabase {
		h.Shutdown()
		return nil
	}
	h.SetCookie(orchestrators.CookieWaitStop)
	return nil
}
