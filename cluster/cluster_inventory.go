// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/config"
)

// The kinds of an inventory row (InventoryItem.Kind).
const (
	InventoryKindDatabase = "database"
	InventoryKindProxy    = "proxy"
	InventoryKindApp      = "app"
	InventoryKindCDC      = "cdc"
	InventoryKindAgent    = "agent"
)

// InventoryItem is one monitored object of a cluster, flattened for the instance-wide
// inventory grid (GET /api/global/inventory, #1843): a database server, a proxy, an app or a
// CDC link. It carries identity, state and the provisioned sizing only, never a credential.
// CpuCores, MemoryGB and DiskGB are the provisioned values of the cluster configuration
// (prov-db-*, prov-proxy-*) or of the app's own configuration (prov-app-*), parsed with the
// configuration's unit parser (a bare memory is MB, a bare disk GB, "4G" or "1T" converted) and
// given as numbers in GB; 0 when unset or unreadable. A CDC link is not provisioned here: 0.
type InventoryItem struct {
	Cluster       string   `json:"cluster"`
	Topology      string   `json:"topology"` // the cluster's topology (master-slave, galera, ...)
	Uri           string   `json:"uri"`      // the replication-manager instance the object belongs to (api-public-url)
	Kind          string   `json:"kind"`     // database | proxy | app | cdc | agent
	Id            string   `json:"id"`
	Name          string   `json:"name"`
	Host          string   `json:"host"`
	Port          string   `json:"port"`
	Engine        string   `json:"engine"` // database flavor, proxy type, app type, CDC plugin
	Version       string   `json:"version"`
	State         string   `json:"state"`
	PrevState     string   `json:"prevState"`
	IsMaintenance bool     `json:"isMaintenance"`
	CpuCores      float64  `json:"cpuCores"`
	MemoryGB      float64  `json:"memoryGb"`
	DiskGB        float64  `json:"diskGb"`
	Orchestrator  string   `json:"orchestrator"`
	Node          string   `json:"node"` // the agent it runs on, else the one it is placed on
	ServiceName   string   `json:"serviceName"`
	Tags          []string `json:"tags"`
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

// inventoryNode: the agent the object runs on, else the one it is placed on.
func inventoryNode(working, placed string) string {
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
			Node: m.GetAgent(), Tags: []string{},
		}
		if v := m.GetVersion(); v != nil {
			it.Engine = v.Flavor
			it.Version = v.ToString()
		}
		switch o := m.(type) {
		case *ServerMonitor:
			it.Kind = InventoryKindDatabase
			it.IsMaintenance = o.IsMaintenance
			it.Node = inventoryNode(o.GetWorkingAgent(), o.Agent)
			it.Orchestrator = orchestrator
			if conf != nil {
				it.CpuCores, it.MemoryGB, it.DiskGB = inventorySizing(conf.ProvCores, conf.ProvMem, conf.ProvDisk)
				it.Tags = inventoryTags(conf.ProvTags)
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
			Node: inventoryNode(p.GetWorkingAgent(), p.GetAgent()), Tags: []string{},
		}
		if conf != nil {
			it.CpuCores, it.MemoryGB, it.DiskGB = inventorySizing(conf.ProvProxCores, conf.ProvProxMem, conf.ProvProxDisk)
			it.Tags = inventoryTags(conf.ProvProxTags)
		}
		items = append(items, it)
	}

	for _, a := range cluster.GetAppsCopy() {
		if a == nil {
			continue
		}
		items = append(items, a.inventoryItem(cluster.Name, orchestrator))
	}
	topology, uri := cluster.GetTopology(), ""
	if conf != nil {
		uri = conf.APIPublicURL
	}
	for i := range items {
		items[i].Topology, items[i].Uri = topology, uri
	}
	return items
}

// inventoryItem reads the app under its lock (its refresh workers write it).
func (app *App) inventoryItem(clusterName, orchestrator string) InventoryItem {
	app.Lock()
	defer app.Unlock()
	it := InventoryItem{
		Cluster: clusterName, Kind: InventoryKindApp, Id: app.Id, Name: app.Name, Host: app.Host,
		Port: app.Port, Engine: app.Type, Version: app.Version, State: app.State, PrevState: app.PrevState,
		ServiceName: app.ServiceName, Orchestrator: orchestrator, Node: app.Agent, Tags: []string{},
	}
	if c := app.AppConfig; c != nil {
		it.CpuCores, it.MemoryGB, it.DiskGB = inventorySizing(c.ProvAppCpuCores, c.ProvAppMem, c.ProvAppDisk)
	}
	return it
}

// InventoryAgents returns the orchestrator's agents (nodes) the cluster runs on, one row each, as
// the cluster's Agents page lists them (cluster.Agents): host, OS and kernel (Engine), cores,
// memory, version and status. An agent reports no disk. Cluster is this cluster; the instance
// view merges the rows of an agent serving several clusters (MergeInventoryAgents).
func (cluster *Cluster) InventoryAgents() []InventoryItem {
	items := []InventoryItem{}
	orchestrator, uri := "", ""
	if cluster.Conf != nil {
		orchestrator, uri = cluster.Conf.ProvOrchestrator, cluster.Conf.APIPublicURL
	}
	for _, a := range cluster.Agents {
		name := a.HostName
		if name == "" {
			name = a.Id
		}
		if name == "" {
			continue
		}
		items = append(items, InventoryItem{
			Cluster: cluster.Name, Kind: InventoryKindAgent, Id: name, Name: name, Host: name,
			Engine: strings.TrimSpace(a.OsName + " " + a.OsKernel), Version: a.Version, State: a.Status,
			CpuCores: float64(a.CpuCores), MemoryGB: math.Round(float64(a.MemBytes)/(1<<30)*100) / 100,
			Orchestrator: orchestrator, Node: name, Uri: uri, Tags: []string{},
		})
	}
	return items
}

// MergeInventoryAgents folds the agent rows of several clusters into one row per agent (by
// host), its Cluster the comma-separated, sorted list of the clusters it serves.
func MergeInventoryAgents(rows []InventoryItem) []InventoryItem {
	byHost := map[string]*InventoryItem{}
	clusters := map[string][]string{}
	order := []string{}
	for _, r := range rows {
		if _, ok := byHost[r.Host]; !ok {
			row := r
			byHost[r.Host] = &row
			order = append(order, r.Host)
		}
		clusters[r.Host] = append(clusters[r.Host], r.Cluster)
	}
	out := make([]InventoryItem, 0, len(order))
	sort.Strings(order)
	for _, h := range order {
		row := *byHost[h]
		names := clusters[h]
		sort.Strings(names)
		row.Cluster = strings.Join(names, ", ")
		out = append(out, row)
	}
	return out
}
