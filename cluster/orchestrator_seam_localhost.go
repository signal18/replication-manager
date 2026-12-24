// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"os"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators/localhost"
)

// The seam of the localhost backend (plugins/orchestrators/localhost Orchestrator, which
// implements the Service itself: processes on the monitor host): its settings, built from the
// cluster's configuration at each call, its logger, the handles of the database servers and
// proxies it acts on, and the composition with the cluster-side part (hostSide, and the database
// tag defaults, which change the cluster's configurator). The only file of the cluster package
// that imports the backend.

// localhostOrchestrator is the localhost backend composed with its cluster-side part.
type localhostOrchestrator struct {
	backendOrchestrator
	hostSide
	hostUnsupported
	cluster *Cluster
}

var _ Orchestrator = (*localhostOrchestrator)(nil)

func newLocalhostOrchestrator(cluster *Cluster, name string) *localhostOrchestrator {
	o := &localhostOrchestrator{cluster: cluster, hostSide: hostSide{cluster}}
	o.hostUnsupported = hostUnsupported{&unsupportedOrchestrator{orch: o}}
	o.backendOrchestrator = cluster.localhostBackend(name, o.unsupportedOrchestrator)
	return o
}

// localhostBackend is the localhost backend named name, answering what it does not do with u.
func (cluster *Cluster) localhostBackend(name string, u *unsupportedOrchestrator) *localhost.Orchestrator {
	return localhost.New(localhost.Seam{
		Name:     name,
		Settings: cluster.localhostSettings,
		Log: func(level string, format string, args ...interface{}) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, level, format, args...)
		},
		Unsupported: u,
		Database: func(d ServiceDescription) localhost.DatabaseHandle {
			return localhostHandle{cluster, cluster.serviceOf(d).server}
		},
		Proxy: func(d ServiceDescription) localhost.ProxyHandle {
			return localhostProxyHandle{cluster.serviceOf(d).proxy}
		},
	})
}

// localhostSettings are the keys the backend reads.
func (cluster *Cluster) localhostSettings() localhost.Settings {
	return localhost.Settings{
		BinaryBasedir: cluster.Conf.ProvDBBinaryBasedir,
		ClientBasedir: cluster.Conf.ProvDBClientBasedir,
		GoOS:          cluster.Conf.GoOS,
		GoArch:        cluster.Conf.GoArch,
	}
}

// ApplyDatabaseTagDefaults: packages on the monitor's host, no docker, no threadpool.
func (o *localhostOrchestrator) ApplyDatabaseTagDefaults() error {
	o.cluster.DropDBTagConfig("docker")
	o.cluster.DropDBTagConfig("threadpool")
	o.cluster.AddDBTagConfig("pkg")
	return nil
}

// localhostProvisionDatabase provisions a localhost database server (the backend's Provision);
// the shard proxy provisioning calls it directly.
func (cluster *Cluster) localhostProvisionDatabase(server *ServerMonitor) error {
	return cluster.localhostBackend(config.ConstOrchestratorLocalhost, nil).ProvisionDatabase(localhostHandle{cluster, server})
}

// localhostUnprovisionDatabase removes a localhost database server (the backend's Unprovision).
func (cluster *Cluster) localhostUnprovisionDatabase(server *ServerMonitor) error {
	return cluster.localhostBackend(config.ConstOrchestratorLocalhost, nil).UnprovisionDatabase(localhostHandle{cluster, server})
}

// localhostHandle is a database server as the localhost backend acts on it.
type localhostHandle struct {
	cluster *Cluster
	server  *ServerMonitor
}

func (h localhostHandle) Describe() ServiceDescription {
	return h.cluster.describeServiceIdentity(h.server)
}

// Files are the server's working directory, socket, identity and login.
func (h localhostHandle) Files() localhost.Database {
	server := h.server
	reset := "RESET MASTER"
	if server.DBVersion.IsMySQLOrPerconaGreater84() {
		reset = "RESET BINARY LOGS AND GTIDS"
	}
	return localhost.Database{Datadir: server.Datadir, Socket: server.GetDatabaseSocket(), ID: server.Id,
		User: server.User, Pass: server.Pass, DSN: server.DSN, ResetBinaryLogs: reset}
}

func (h localhostHandle) Shutdown() error { return h.server.Shutdown() }

func (h localhostHandle) RenderConfig() { h.server.GetDatabaseConfig() }

func (h localhostHandle) Stop() error {
	h.server.ReplicationLink().Stop(LinkByServiceStop)
	return h.server.Shutdown()
}

func (h localhostHandle) SetProcess(p *os.Process) { h.server.Process = p }

func (h localhostHandle) Unprovisioned() { h.server.ClusterGroup.master = nil }

// localhostProxyHandle is a proxy: it runs its own process (HostProcessProxy, #2691).
type localhostProxyHandle struct{ prx DatabaseProxy }

func (h localhostProxyHandle) RenderConfig() { h.prx.GetProxyConfig() }

func (h localhostProxyHandle) Process() (localhost.Process, bool) {
	p, ok := h.prx.(HostProcessProxy)
	if !ok {
		return nil, false
	}
	return p, true
}
