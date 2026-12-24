// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"github.com/signal18/replication-manager/plugins/orchestrators/slapos"
)

// The seam of the SlapOS backend (plugins/orchestrators/slapos Orchestrator, which implements the
// Service itself): the handles of the database servers and proxies it marks (their cookies, the
// SQL shutdown, their identity description), and the composition with the cluster-side part
// every host backend shares (hostSide). The proxy provision and unprovision were empty: the
// backend answers ErrOrchestratorNotSupported. The only file of the cluster package that imports
// the backend.

// slapOSOrchestrator is the SlapOS backend composed with its cluster-side part.
type slapOSOrchestrator struct {
	backendOrchestrator
	hostSide
	hostUnsupported
}

var _ Orchestrator = (*slapOSOrchestrator)(nil)

func newSlapOSOrchestrator(cluster *Cluster, name string) *slapOSOrchestrator {
	o := &slapOSOrchestrator{hostSide: hostSide{cluster}}
	o.hostUnsupported = hostUnsupported{&unsupportedOrchestrator{orch: o}}
	o.backendOrchestrator = slapos.NewOrchestrator(slapos.Seam{
		Name:        name,
		Unsupported: o.unsupportedOrchestrator,
		Database: func(d ServiceDescription) slapos.Handle {
			return slapOSDatabaseHandle{cluster, cluster.serviceOf(d).server}
		},
		Proxy: func(d ServiceDescription) slapos.Handle {
			return slapOSProxyHandle{cluster, cluster.serviceOf(d).proxy}
		},
	})
	return o
}

// slapOSDatabaseHandle is a database server as the backend marks it (orchestrators.ServiceHandle).
type slapOSDatabaseHandle struct {
	cluster *Cluster
	server  *ServerMonitor
}

func (h slapOSDatabaseHandle) Describe() ServiceDescription {
	return h.cluster.describeServiceIdentity(h.server)
}

func (h slapOSDatabaseHandle) SetCookie(c orchestrators.Cookie) {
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

func (h slapOSDatabaseHandle) Shutdown() error { return h.server.Shutdown() }

// slapOSProxyHandle is a proxy as the backend marks it (orchestrators.ServiceHandle).
type slapOSProxyHandle struct {
	cluster *Cluster
	prx     DatabaseProxy
}

func (h slapOSProxyHandle) Describe() ServiceDescription {
	return h.cluster.describeProxyIdentity(h.prx)
}

func (h slapOSProxyHandle) SetCookie(c orchestrators.Cookie) {
	switch c {
	case orchestrators.CookieWaitStart:
		h.prx.SetWaitStartCookie()
	case orchestrators.CookieWaitStop:
		h.prx.SetWaitStopCookie()
	}
}

func (h slapOSProxyHandle) Shutdown() error { return nil }
