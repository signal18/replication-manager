// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package opensvc

import (
	"fmt"
	"sync"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/credstore"
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/plugins/orchestrators"
)

// The cluster's namespace on the agent (its secret, its domain, its removal), the pools, the
// terminal of a service, the compute sensor scrape and the routes of an app.

// NamespaceSeam is what the namespace's methods ask of the cluster.
type NamespaceSeam struct {
	// Store is the sec object namespace/object reached through the cluster's agent.
	Store func(namespace, object string) *Store
	// ServerStoreRefused: the server-level store names another plugin than OpenSVC's.
	ServerStoreRefused error
	// Pools is the cluster's pool list cache.
	Pools *PoolCache
	// ComputeUnits are the apps and proxies the compute sensor measures, and the ingest of a
	// reading; none when the cluster keeps no resource readings or does not monitor them.
	ComputeUnits func() ([]ComputeUnit, func(u ComputeUnit, start, end time.Time, memBytes int64, cores float64))
}

// Domain: <namespace>.svc.<prov-orchestrator-cluster> with prov-net-cni.
func (o *Orchestrator) Domain(n orchestrators.NamespaceDescription) (string, error) {
	s := o.seam.Settings()
	if !s.NetCNI {
		return "", o.notSupported("ServiceDomain")
	}
	return "." + n.Name + ".svc." + s.OrchestratorCluster, nil
}

// Secrets: the cluster's env secret, or system/sec/repman reached through this cluster's agent
// for the server level (n.Plugin), whose namespace is the server level's own.
func (o *Orchestrator) Secrets(n orchestrators.NamespaceDescription) (credstore.StoreWriter, error) {
	if n.Plugin == "" {
		return o.seam.Namespace.Store(o.seam.Cluster.ClusterName(), EnvObject), nil
	}
	if n.Plugin != config.ConstSecretKvPluginOpenSVC {
		return nil, o.seam.Namespace.ServerStoreRefused
	}
	s := o.seam.Namespace.Store(config.ConstSecretKvOpenSVCServerNamespace, config.ConstSecretKvOpenSVCServerObject)
	s.Prefixed = true
	return s, nil
}

// RemoveNamespace removes the cluster's env secret and config; a failure is logged.
func (o *Orchestrator) RemoveNamespace(orchestrators.NamespaceDescription) error {
	if err := o.backend().RemoveNamespace(o.seam.Cluster.Namespace("")); err != nil {
		o.seam.Log(config.LvlErr, "Can not unprovision the cluster's secret and config:  %s ", err)
	}
	return nil
}

// FreePort: the agent places the services itself.
func (o *Orchestrator) FreePort(n orchestrators.NamespaceDescription) (string, error) {
	return o.seam.Unsupported.FreePort(n)
}

// CreateNamespace: the provisions create the namespace themselves.
func (o *Orchestrator) CreateNamespace(n orchestrators.NamespaceDescription) error {
	return o.seam.Unsupported.CreateNamespace(n)
}

// WriteEnvConfigKey writes the key in the cluster's env config object, through the cluster API
// (v3 or v2).
func (o *Orchestrator) WriteEnvConfigKey(key string, value string) error {
	svc := o.seam.Connect()
	if svc.IsV3() {
		return svc.CreateConfigKeyValue(o.seam.Cluster.ClusterName(), EnvObject, key, value)
	}
	return svc.CreateConfigKeyValueV2(o.seam.Cluster.ClusterName(), EnvObject, key, value)
}

// EnvSecretKey reads a key of the cluster's env secret (v3 agents).
func (o *Orchestrator) EnvSecretKey(svc opensvc.Collector, key string) ([]byte, error) {
	return svc.GetSecretKeyValueV3(o.seam.Cluster.ClusterName(), EnvObject, key)
}

// TerminalCommand is the shell served in the service's container (gotty), as the API opens it.
func (o *Orchestrator) TerminalCommand(req orchestrators.TerminalRequest) (orchestrators.TerminalCommand, error) {
	rid := req.RID
	if rid == "" {
		var ok bool
		if rid, ok = o.DefaultContainer(req.Target); !ok {
			return orchestrators.TerminalCommand{}, fmt.Errorf("no default container for a %s terminal", req.Target)
		}
	}
	url, node, version := o.Terminal(req.ServiceName, rid, req.Agent)
	return orchestrators.TerminalCommand{URL: url, Node: node, Version: version}, nil
}

// Terminal is the URL of the shell served in the container rid of the service srv, the node it
// runs on and the API version.
func (o *Orchestrator) Terminal(srv string, rid string, agent string) (string, string, string) {
	return o.backend().Terminal(srv, rid, agent)
}

// DefaultContainer: the database and app containers; a proxy terminal names its resource.
func (o *Orchestrator) DefaultContainer(target orchestrators.TerminalTarget) (string, bool) {
	switch target {
	case orchestrators.TerminalTargetServer:
		return "container#db", true
	case orchestrators.TerminalTargetApp:
		return "container#app", true
	}
	return "", false
}

// PoolCacheTTL is how long the pool list is served from the cache.
const PoolCacheTTL = 5 * time.Minute

// PoolCache is a cluster's pool list, kept PoolCacheTTL.
type PoolCache struct {
	mu    sync.RWMutex
	pools []opensvc.PoolInfo
	at    time.Time
}

// ClonePools is a deep copy of a pool list.
func ClonePools(pools []opensvc.PoolInfo) []opensvc.PoolInfo {
	if len(pools) == 0 {
		return nil
	}

	cloned := make([]opensvc.PoolInfo, len(pools))
	for i, p := range pools {
		caps := make([]string, len(p.Capabilities))
		copy(caps, p.Capabilities)
		p.Capabilities = caps
		cloned[i] = p
	}
	return cloned
}

// PoolList is the agent's pool list, from the cache when fresh (unless forceRefresh).
func (o *Orchestrator) PoolList(ttl time.Duration, forceRefresh bool) ([]opensvc.PoolInfo, error) {
	c := o.seam.Namespace.Pools
	if !forceRefresh && ttl > 0 {
		c.mu.RLock()
		cacheFresh := !c.at.IsZero() && time.Since(c.at) < ttl
		if cacheFresh {
			cached := ClonePools(c.pools)
			c.mu.RUnlock()
			return cached, nil
		}
		c.mu.RUnlock()
	}

	// Multiple goroutines may reach here concurrently after the read-lock window.
	// The last writer wins; results are deterministic, so this is benign for a long TTL.
	svc := o.seam.Connect()
	pools, err := svc.GetPoolInfoList()
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	c.pools = ClonePools(pools)
	c.at = time.Now()
	c.mu.Unlock()

	return ClonePools(pools), nil
}

// Storages are the agent's pools.
func (o *Orchestrator) Storages() ([]orchestrators.Storage, error) {
	pools, err := o.PoolList(PoolCacheTTL, false)
	if err != nil {
		return nil, err
	}
	storages := make([]orchestrators.Storage, 0, len(pools))
	for _, pool := range pools {
		storages = append(storages, orchestrators.Storage{Name: pool.Name, Type: "pool", Shared: pool.Shared, Capabilities: pool.Capabilities})
	}
	return storages, nil
}

// ScrapeResourceSensors measures every app and proxy of the cluster from the om3 pg metrics of
// their agents and records the readings (the same path the sidecar sensor pushed to). Runs every
// 10 ticks. Off switch: monitoring-system-resources.
func (o *Orchestrator) ScrapeResourceSensors() error {
	if o.seam.Settings().UseCollectorAPI {
		return nil
	}
	units, ingest := o.seam.Namespace.ComputeUnits()
	if len(units) == 0 {
		return nil
	}
	o.backend().ScrapeComputeSensors(units, o.seam.Settings().CollectorHost, ingest)
	return nil
}

// AppRoutesHandle is what the routes of an app ask of it.
type AppRoutesHandle interface {
	// WithdrawRoutes deletes the app's fragments from every gateway.
	WithdrawRoutes() error
	// ManagedCNAME: the name is a managed DNS name; DeprovisionDNS removes it.
	ManagedCNAME(cname string) bool
	DeprovisionDNS(cname string) error
}

// ProvisionRoutes publishes the app's routes on the gateways.
func (o *Orchestrator) ProvisionRoutes(d orchestrators.ServiceDescription) error {
	return o.seam.App(d).ProvisionRoutes()
}

// WithdrawRoutes deletes the app's fragments from the gateways.
func (o *Orchestrator) WithdrawRoutes(d orchestrators.ServiceDescription) error {
	return o.seam.App(d).WithdrawRoutes()
}

// WithdrawDropped withdraws the app's gateway routes and the managed CNAMEs of its routes (a
// dropped app kept its HAProxy fragment and its CNAME, 2026-10-02).
func (o *Orchestrator) WithdrawDropped(d orchestrators.ServiceDescription, appcnf *config.AppConfig) error {
	h := o.seam.App(d)
	if err := h.WithdrawRoutes(); err != nil {
		o.seam.LogModule(config.ConstLogModGeneral, config.LvlWarn, "Drop app %s: gateway routes not withdrawn: %s", h.Name(), err)
	}
	if appcnf != nil && appcnf.Deployment != nil {
		for _, route := range appcnf.Deployment.Routes {
			if route.CName == "" {
				continue
			}
			if h.ManagedCNAME(route.CName) {
				if err := h.DeprovisionDNS(route.CName); err != nil {
					o.seam.LogModule(config.ConstLogModGeneral, config.LvlWarn, "Drop app %s: CNAME %s not removed: %s", h.Name(), route.CName, err)
				}
			}
		}
	}
	return nil
}

// ServiceConfig is the database server's service definition as the API serves it: its
// collector-API template, or its v2 definition; empty when it cannot be rendered.
func (o *Orchestrator) ServiceConfig(h DatabaseHandle) []byte {
	agent, err := o.DatabaseAgent(h)
	if err != nil {
		o.seam.Log(config.LvlErr, "Can't OpenSVCFoundDatabaseAgent in service config %s", err)
		return []byte("")
	}
	if o.seam.Settings().UseCollectorAPI {
		svc := o.seam.Connect()
		res, err := h.CollectorTemplate(svc, agent, h.Identity().ID)
		if err != nil {
			o.seam.Log(config.LvlErr, "Can't create OpenSVC config template %s", err)
			return []byte("")
		}
		return []byte(res)
	}
	res, err := h.RenderV2()
	if err != nil {
		o.seam.Log(config.LvlErr, "Can't create OpenSVC config template  %s", err)
		return []byte("")
	}
	return res
}
