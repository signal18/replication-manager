// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"github.com/signal18/replication-manager/plugins/orchestrators/slapos"
)

// slapOSOrchestrator is the adapter of the SlapOS backend (plugins/orchestrators/slapos) to the
// Orchestrator interface: the only file of the cluster package that imports it. Each call
// describes the service and hands the backend a handle of it (its cookies, the SQL shutdown).
// The proxy provision and unprovision were empty: the adapter answers ErrOrchestratorNotSupported.
type slapOSOrchestrator struct {
	unsupportedOrchestrator
	cluster *Cluster
	backend *slapos.Backend
}

var _ Orchestrator = (*slapOSOrchestrator)(nil)

func newSlapOSOrchestrator(cluster *Cluster, name string) *slapOSOrchestrator {
	o := &slapOSOrchestrator{cluster: cluster, backend: slapos.New(name)}
	o.unsupportedOrchestrator.orch = o
	return o
}

func (o *slapOSOrchestrator) Name() string               { return o.backend.Name() }
func (o *slapOSOrchestrator) Type() string               { return o.backend.Type() }
func (o *slapOSOrchestrator) Traits() OrchestratorTraits { return o.backend.Traits() }

// DatabaseResizer: the client change-script, a restart when none is set.
func (o *slapOSOrchestrator) DatabaseResizer() (ResourceResizer, error) {
	return scriptResizer{o.cluster}, nil
}

func (o *slapOSOrchestrator) Layout(server *ServerMonitor) ServiceLayout {
	return o.cluster.databaseLayout(server)
}

func (o *slapOSOrchestrator) ProxyLayout(prx DatabaseProxy) ServiceLayout {
	return o.cluster.proxyLayout(prx)
}

// Check: the partitions are listed by SlapOS (none here), as before.
func (o *slapOSOrchestrator) Check() error {
	_, err := o.Nodes()
	return err
}

func (o *slapOSOrchestrator) Nodes() ([]Agent, error) { return o.backend.Nodes() }

// The Service of the SlapOS backend: the description resolved to its service (serviceOf) for
// its handle, the identity with the software release delivery. A proxy is started and stopped
// only.

func (o *slapOSOrchestrator) Provision(d ServiceDescription) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.unsupportedOrchestrator.Provision(d)
	}
	server := o.cluster.serviceOf(d).server
	return o.backend.Provision(o.describe(server), databaseHandle{server})
}

func (o *slapOSOrchestrator) Unprovision(d ServiceDescription) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.unsupportedOrchestrator.Unprovision(d)
	}
	server := o.cluster.serviceOf(d).server
	return o.backend.Unprovision(o.describe(server), databaseHandle{server})
}

func (o *slapOSOrchestrator) Start(d ServiceDescription, node string) error {
	ref := o.cluster.serviceOf(d)
	switch d.Kind {
	case orchestrators.KindDatabase:
		return o.backend.Start(o.describe(ref.server), databaseHandle{ref.server})
	case orchestrators.KindProxy:
		return o.backend.Start(o.describeProxy(ref.proxy), proxyHandle{ref.proxy})
	}
	return o.unsupportedOrchestrator.Start(d, node)
}

func (o *slapOSOrchestrator) Stop(d ServiceDescription, node string) error {
	ref := o.cluster.serviceOf(d)
	switch d.Kind {
	case orchestrators.KindDatabase:
		return o.backend.Stop(o.describe(ref.server), databaseHandle{ref.server})
	case orchestrators.KindProxy:
		return o.backend.Stop(o.describeProxy(ref.proxy), proxyHandle{ref.proxy})
	}
	return o.unsupportedOrchestrator.Stop(d, node)
}

// describe is the server's identity, delivered by a software release (SERVICE_DESCRIPTION.md
// section 8: what differs on SlapOS is the delivery).
func (o *slapOSOrchestrator) describe(server *ServerMonitor) ServiceDescription {
	d := o.cluster.describeServiceIdentity(server)
	d.Delivery.Kind = orchestrators.DeliverySoftwareRelease
	return d
}

func (o *slapOSOrchestrator) describeProxy(prx DatabaseProxy) ServiceDescription {
	d := o.cluster.describeProxyIdentity(prx)
	d.Delivery.Kind = orchestrators.DeliverySoftwareRelease
	return d
}

// databaseHandle is a database server as a backend may act on it (orchestrators.ServiceHandle).
type databaseHandle struct{ server *ServerMonitor }

func (h databaseHandle) SetCookie(c orchestrators.Cookie) {
	switch c {
	case orchestrators.CookieProvision:
		h.server.SetProvisionCookie()
	case orchestrators.CookieUnprovision:
		h.server.SetUnprovisionCookie()
	case orchestrators.CookieWaitStart:
		h.server.SetWaitStartCookie()
	case orchestrators.CookieWaitStop:
		h.server.SetWaitStopCookie()
	}
}

func (h databaseHandle) Shutdown() error { return h.server.Shutdown() }

// proxyHandle is a proxy as a backend may act on it (orchestrators.ServiceHandle).
type proxyHandle struct{ prx DatabaseProxy }

func (h proxyHandle) SetCookie(c orchestrators.Cookie) {
	switch c {
	case orchestrators.CookieWaitStart:
		h.prx.SetWaitStartCookie()
	case orchestrators.CookieWaitStop:
		h.prx.SetWaitStopCookie()
	}
}

func (h proxyHandle) Shutdown() error { return nil }
