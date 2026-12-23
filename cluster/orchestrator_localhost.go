// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"os"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"github.com/signal18/replication-manager/plugins/orchestrators/localhost"
)

// localhostOrchestrator is the adapter of the localhost backend (plugins/orchestrators/localhost,
// processes on the monitor host) to the Orchestrator interface: the only file of the cluster
// package that imports it. StopDatabaseService keeps the stop prov.go always ran for a localhost
// server: the on-premise SQL shutdown. The backend's unprovision stops the server's replication
// link first; switching the stop to it changes a stop path, so it waits for its own decision
// (design 1.1). A proxy runs its own process (HostProcessProxy, #2691).
type localhostOrchestrator struct {
	unsupportedOrchestrator
	cluster *Cluster
	name    string
}

var _ Orchestrator = (*localhostOrchestrator)(nil)

func newLocalhostOrchestrator(cluster *Cluster, name string) *localhostOrchestrator {
	o := &localhostOrchestrator{cluster: cluster, name: name}
	o.unsupportedOrchestrator.orch = o
	return o
}

func (o *localhostOrchestrator) Name() string { return o.name }
func (o *localhostOrchestrator) Type() string { return config.ConstOrchestratorLocalhost }

func (o *localhostOrchestrator) Traits() OrchestratorTraits {
	return OrchestratorTraits{
		HasImage:           true,
		StartFetchesConfig: true,
		HostIsLocal:        true,
		// the processes render and apply their configuration at each start
		StartAppliesConfig: true,
	}
}

// ApplyDatabaseTagDefaults: packages on the monitor's host, no docker, no threadpool.
func (o *localhostOrchestrator) ApplyDatabaseTagDefaults() error {
	o.cluster.DropDBTagConfig("docker")
	o.cluster.DropDBTagConfig("threadpool")
	o.cluster.AddDBTagConfig("pkg")
	return nil
}

// FreeServicePort is a free port on the monitor's host.
func (o *localhostOrchestrator) FreePort(NamespaceDescription) (string, error) {
	return o.cluster.localhostBackend().FreePort()
}

// DatabaseResizer: the client change-script, a restart when none is set.
func (o *localhostOrchestrator) DatabaseResizer() (ResourceResizer, error) {
	return scriptResizer{o.cluster}, nil
}

func (o *localhostOrchestrator) Layout(server *ServerMonitor) ServiceLayout {
	return o.cluster.databaseLayout(server)
}

func (o *localhostOrchestrator) ProxyLayout(prx DatabaseProxy) ServiceLayout {
	return o.cluster.proxyLayout(prx)
}

// Check lists the node: the monitor host itself.
func (o *localhostOrchestrator) Check() error {
	_, err := o.Nodes()
	return err
}

func (o *localhostOrchestrator) Nodes() ([]Agent, error) { return o.cluster.localhostBackend().Nodes() }

// The Service of the localhost backend: each method resolves the description to its service
// (serviceOf) and calls what the per-kind method of the same action called.

func (o *localhostOrchestrator) Provision(d ServiceDescription) error {
	ref := o.cluster.serviceOf(d)
	switch d.Kind {
	case orchestrators.KindDatabase:
		return o.cluster.localhostProvisionDatabase(ref.server)
	case orchestrators.KindProxy:
		prx := ref.proxy
		prx.GetProxyConfig()
		if p, ok := prx.(HostProcessProxy); ok {
			return p.ProvisionProcess()
		}
		return nil
	}
	return o.unsupportedOrchestrator.Provision(d)
}

func (o *localhostOrchestrator) Unprovision(d ServiceDescription) error {
	ref := o.cluster.serviceOf(d)
	switch d.Kind {
	case orchestrators.KindDatabase:
		return o.cluster.localhostUnprovisionDatabase(ref.server)
	case orchestrators.KindProxy:
		if p, ok := ref.proxy.(HostProcessProxy); ok {
			return p.UnprovisionProcess()
		}
		return nil
	}
	return o.unsupportedOrchestrator.Unprovision(d)
}

func (o *localhostOrchestrator) Start(d ServiceDescription, node string) error {
	ref := o.cluster.serviceOf(d)
	switch d.Kind {
	case orchestrators.KindDatabase:
		c := o.cluster
		return c.localhostBackend().Start(c.describeServiceIdentity(ref.server), localhostDatabase(ref.server), localhostHandle{ref.server})
	case orchestrators.KindProxy:
		if p, ok := ref.proxy.(HostProcessProxy); ok {
			p.StartProcess()
		}
		return nil
	}
	return o.unsupportedOrchestrator.Start(d, node)
}

// Stop: a database with a SQL shutdown, as the on-premise backend does (the result of the
// shutdown is not returned, as before).
func (o *localhostOrchestrator) Stop(d ServiceDescription, node string) error {
	ref := o.cluster.serviceOf(d)
	switch d.Kind {
	case orchestrators.KindDatabase:
		ref.server.Shutdown()
		return nil
	case orchestrators.KindProxy:
		if p, ok := ref.proxy.(HostProcessProxy); ok {
			p.StopProcess()
		}
		return nil
	}
	return o.unsupportedOrchestrator.Stop(d, node)
}

// localhostBackend is the backend with the cluster's settings.
func (cluster *Cluster) localhostBackend() *localhost.Backend {
	return &localhost.Backend{
		Settings: localhost.Settings{
			BinaryBasedir: cluster.Conf.ProvDBBinaryBasedir,
			ClientBasedir: cluster.Conf.ProvDBClientBasedir,
			GoOS:          cluster.Conf.GoOS,
			GoArch:        cluster.Conf.GoArch,
		},
		Log: func(level string, format string, args ...interface{}) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, level, format, args...)
		},
	}
}

// localhostProvisionDatabase provisions a localhost database server (the backend's Provision);
// the shard proxy provisioning calls it directly.
func (cluster *Cluster) localhostProvisionDatabase(server *ServerMonitor) error {
	return cluster.localhostBackend().Provision(cluster.describeServiceIdentity(server), localhostDatabase(server), localhostHandle{server})
}

// localhostUnprovisionDatabase removes a localhost database server (the backend's Unprovision).
func (cluster *Cluster) localhostUnprovisionDatabase(server *ServerMonitor) error {
	return cluster.localhostBackend().Unprovision(cluster.describeServiceIdentity(server), localhostDatabase(server), localhostHandle{server})
}

// localhostDatabase is the server's working directory, socket, identity and login.
func localhostDatabase(server *ServerMonitor) localhost.Database {
	reset := "RESET MASTER"
	if server.DBVersion.IsMySQLOrPerconaGreater84() {
		reset = "RESET BINARY LOGS AND GTIDS"
	}
	return localhost.Database{Datadir: server.Datadir, Socket: server.GetDatabaseSocket(), ID: server.Id,
		User: server.User, Pass: server.Pass, DSN: server.DSN, ResetBinaryLogs: reset}
}

// localhostHandle is a database server as the localhost backend acts on it.
type localhostHandle struct{ server *ServerMonitor }

func (h localhostHandle) RenderConfig() { h.server.GetDatabaseConfig() }

func (h localhostHandle) Stop() error {
	h.server.ReplicationLink().Stop(LinkByServiceStop)
	return h.server.Shutdown()
}

func (h localhostHandle) SetProcess(p *os.Process) { h.server.Process = p }

func (h localhostHandle) Unprovisioned() { h.server.ClusterGroup.master = nil }
