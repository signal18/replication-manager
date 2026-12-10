// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"math"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/releases"
)

// The kinds of an inventory row (InventoryItem.Kind).
const (
	InventoryKindDatabase = "database"
	InventoryKindProxy    = "proxy"
	InventoryKindApp      = "app"
	InventoryKindCDC      = "cdc"
)

// InventoryItem is one monitored object of a cluster, flattened for the instance-wide
// inventory grid (GET /api/global/inventory, #1843): a database server, a proxy, an app or a
// CDC link. It carries identity, state and the provisioned sizing only, never a credential.
// CpuCores, MemoryGB and DiskGB are the provisioned values of the cluster configuration
// (prov-db-*, prov-proxy-*) or of the app's own configuration (prov-app-*), parsed with the
// configuration's unit parser (a bare memory is MB, a bare disk GB, "4G" or "1T" converted) and
// given as numbers in GB; 0 when unset or unreadable. A CDC link is not provisioned here: 0.
type InventoryItem struct {
	Cluster       string  `json:"cluster"`
	Topology      string  `json:"topology"` // the cluster's topology (master-slave, galera, ...)
	Uri           string  `json:"uri"`      // the replication-manager instance the object belongs to (api-public-url)
	Kind          string  `json:"kind"`     // database | proxy | app | cdc
	Id            string  `json:"id"`
	Name          string  `json:"name"`
	Host          string  `json:"host"`
	Port          string  `json:"port"`
	Engine        string  `json:"engine"` // database flavor, proxy type, app type, CDC plugin
	Version       string  `json:"version"`
	State         string  `json:"state"`
	PrevState     string  `json:"prevState"`
	// Status, StatusLevel: the monitor's own status in one word and its level (Monitor
	// StatusSummary: a product-monitored app's GREEN, LOADING, READONLY...), "" for a server or a link
	// internal, as MonitorRow's: the inventory shows the row's state, never a product's word
	Status      string `json:"-"`
	StatusLevel string `json:"-"`
	IsMaintenance bool    `json:"isMaintenance"`
	CpuCores      float64 `json:"cpuCores"`
	MemoryGB      float64 `json:"memoryGb"`
	DiskGB        float64 `json:"diskGb"`
	Orchestrator  string  `json:"orchestrator"`
	Agent         string  `json:"agent"` // the orchestrator agent it runs on, else the one it is placed on
	// SourceCluster: the cluster that owns the object when another cluster lists it (a child
	// cluster's server seen under its parent); its agent is read there (ResolveAgents)
	SourceCluster string `json:"sourceCluster,omitempty"`
	// the agent's own description, when the cluster's agent list has it (the Agents page's data)
	AgentOs       string   `json:"agentOs,omitempty"`
	AgentCpuCores int64    `json:"agentCpuCores,omitempty"`
	AgentMemoryGB float64  `json:"agentMemoryGb,omitempty"`
	ServiceName   string   `json:"serviceName"`
	Tags          []string `json:"tags"`
	// Support: the release support of its version (LTS, end of support, newest of its line, next
	// LTS) from the release table and the image list, nil when they say nothing of its flavor
	Support *releases.Support `json:"support,omitempty"`
}

// inventoryTags splits a comma-separated tag setting, empty entries dropped.
func inventoryTags(s string) []string {
	out := []string{}
	for _, t := range strings.Split(s, ",") {
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// The measurement tags of the sizing settings (config.Config prov-*-memory, prov-*-disk-size).
const (
	inventoryMemTag  = "M,bytes,required"
	inventoryDiskTag = "G,bytes,required"
)

// inventorySizing parses the provisioned cores, memory and disk as written in the
// configuration into cores and GB (two decimals); an unset or unreadable value gives 0.
func inventorySizing(cores, mem, disk string) (float64, float64, float64) {
	c, _ := strconv.ParseFloat(strings.TrimSpace(cores), 64)
	var memGB, diskGB float64
	if mb, err := config.ParseUnitMeasurementToInt(inventoryMemTag, mem, true); err == nil {
		memGB = math.Round(float64(mb)/1024*100) / 100
	}
	if gb, err := config.ParseUnitMeasurementToInt(inventoryDiskTag, disk, true); err == nil {
		diskGB = float64(gb)
	}
	return c, memGB, diskGB
}

// inventoryAgent: the agent the object runs on, else the one it is placed on.
func inventoryAgent(working, placed string) string {
	if working != "" {
		return working
	}
	return placed
}

// GetInventory returns the cluster's monitored objects as inventory rows: its database
// servers, its CDC links (both through the Monitor interface), its proxies and its apps.
// Read-only: it reads the same fields the per-cluster topology endpoints already expose.
func (cluster *Cluster) GetInventory() []InventoryItem {
	items := []InventoryItem{}
	conf := cluster.Conf
	orchestrator := ""
	if conf != nil {
		orchestrator = conf.ProvOrchestrator
	}

	monitors := []Monitor{}
	for _, s := range cluster.GetServers() {
		if s != nil {
			monitors = append(monitors, s)
		}
	}
	for _, l := range cluster.CDCLinks {
		if l != nil {
			monitors = append(monitors, l)
		}
	}
	for _, m := range monitors {
		it := InventoryItem{
			Cluster: cluster.Name, Id: m.GetId(), Name: m.GetName(), Host: m.GetHost(), Port: m.GetPort(),
			State: m.GetState(), PrevState: m.GetPrevState(), ServiceName: m.GetServiceName(),
			Agent: m.GetAgent(), Tags: []string{},
		}
		cluster.inventoryMonitorFields(&it, m)
		switch o := m.(type) {
		case *ServerMonitor:
			it.Kind = InventoryKindDatabase
			it.IsMaintenance = o.IsMaintenance
			it.Agent = inventoryAgent(o.GetWorkingAgent(), o.Agent)
			if o.SourceClusterName != "" && o.SourceClusterName != cluster.Name {
				it.SourceCluster = o.SourceClusterName
			}
			it.Orchestrator = orchestrator
			if conf != nil {
				it.CpuCores, it.MemoryGB, it.DiskGB = inventorySizing(conf.ProvCores, conf.ProvMem, conf.ProvDisk)
			}
		case *CDCLink:
			it.Kind = InventoryKindCDC
			if it.Engine == "" {
				it.Engine = o.Link.Flavor
			}
			if o.Link.PluginLabel != "" {
				it.Engine = strings.TrimSpace(o.Link.PluginLabel + " " + it.Engine)
			}
		default:
			it.Kind = m.Kind()
		}
		items = append(items, it)
	}

	for _, p := range cluster.GetProxies() {
		if p == nil {
			continue
		}
		it := InventoryItem{
			Cluster: cluster.Name, Kind: InventoryKindProxy, Id: p.GetId(), Name: p.GetName(),
			Host: p.GetHost(), Port: p.GetPort(), Engine: p.GetType(), Version: p.GetVersion(),
			State: p.GetState(), ServiceName: p.GetServiceName(), Orchestrator: orchestrator,
			Agent: inventoryAgent(p.GetWorkingAgent(), p.GetAgent()), Tags: []string{},
		}
		if conf != nil {
			it.CpuCores, it.MemoryGB, it.DiskGB = inventorySizing(conf.ProvProxCores, conf.ProvProxMem, conf.ProvProxDisk)
			it.Tags = inventoryTags(conf.ProvProxTags)
		}
		items = append(items, it)
	}

	for _, a := range cluster.GetAppsCopy() {
		// an engine app (a PostgreSQL or MariaDB server the cluster runs as an app) is its
		// database row already: listed once, as the server
		if a == nil || cluster.engineServerOfApp(a) != nil {
			continue
		}
		it := a.inventoryItem(cluster.Name, orchestrator)
		cluster.inventoryMonitorFields(&it, a)
		items = append(items, it)
	}
	topology, uri := cluster.GetTopology(), ""
	if conf != nil {
		uri = conf.APIPublicURL
	}
	for i := range items {
		items[i].Topology, items[i].Uri = topology, uri
		cluster.describeInventoryAgent(&items[i])
	}
	return items
}

// inventoryMonitorFields fills what every monitor answers the same way (the Monitor interface):
// its engine and version as its monitor reads them from the live service (a server's flavor and
// version, a product-monitored app's product and version), its status summary, and the tags its
// configurator type selected (prov-db-tags for a MariaDB server, prov-postgres-tags for a
// PostgreSQL one, prov-valkey-tags for a Valkey app...; none for a type without tags).
func (cluster *Cluster) inventoryMonitorFields(it *InventoryItem, m Monitor) {
	if v := m.GetVersion(); v != nil && (v.Major > 0 || v.Flavor != "") {
		it.Engine = v.Flavor
		it.Version = v.ToString()
	}
	// the version as the product writes it, when the monitor keeps it (ClickHouse 26.8.57.3: the
	// parsed version keeps three numbers, for the comparisons)
	if d, ok := m.(interface{ DisplayVersion() string }); ok {
		if s := d.DisplayVersion(); s != "" {
			it.Version = s
		}
	}
	it.Status, it.StatusLevel = m.StatusSummary()
	it.Support = cluster.monitorSupport(m)
	if cluster.Conf != nil {
		if p, _ := cluster.Conf.TypeTags(m.ConfiguratorType()); p != nil {
			it.Tags = inventoryTags(*p)
		}
	}
}

// describeInventoryAgent fills the row's agent description from the cluster's agent list
// (cluster.Agents, the Agents page's data), matched on the host name.
func (cluster *Cluster) describeInventoryAgent(it *InventoryItem) {
	if it.Agent == "" {
		return
	}
	for _, a := range cluster.Agents {
		if a.HostName == it.Agent || a.Id == it.Agent {
			it.AgentOs = strings.TrimSpace(a.OsName + " " + a.OsKernel)
			it.AgentCpuCores = a.CpuCores
			it.AgentMemoryGB = math.Round(float64(a.MemBytes)/(1<<30)*100) / 100
			return
		}
	}
}

// ResolveInventoryAgents reads, for a row of an object another cluster owns (SourceCluster),
// its agent in its owner cluster, where it is placed and runs: the copy a parent cluster keeps
// of its child's server may not carry it. owner returns that cluster, nil when unknown.
func ResolveInventoryAgents(items []InventoryItem, owner func(name string) *Cluster) {
	for i := range items {
		it := &items[i]
		if it.SourceCluster == "" || it.Kind != InventoryKindDatabase {
			continue
		}
		oc := owner(it.SourceCluster)
		if oc == nil {
			continue
		}
		for _, s := range oc.GetServers() {
			if s != nil && (s.Id == it.Id || (s.Host == it.Host && s.Port == it.Port)) {
				if a := inventoryAgent(s.GetWorkingAgent(), s.Agent); a != "" {
					it.Agent = a
				}
				oc.describeInventoryAgent(it)
				break
			}
		}
	}
}

// inventoryItem reads the app under its lock (its refresh workers write it).
func (app *App) inventoryItem(clusterName, orchestrator string) InventoryItem {
	app.Lock()
	defer app.Unlock()
	it := InventoryItem{
		Cluster: clusterName, Kind: InventoryKindApp, Id: app.Id, Name: app.Name, Host: app.Host,
		Port: app.Port, Engine: app.Type, Version: app.Version, State: app.State, PrevState: app.PrevState,
		ServiceName: app.ServiceName, Orchestrator: orchestrator, Agent: app.Agent, Tags: []string{},
	}
	if c := app.AppConfig; c != nil {
		it.CpuCores, it.MemoryGB, it.DiskGB = inventorySizing(c.ProvAppCpuCores, c.ProvAppMem, c.ProvAppDisk)
	}
	return it
}
