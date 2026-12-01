// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import "strings"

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
// CpuCores, Memory (MB) and DiskSize (GB) are the provisioned values of the cluster
// configuration (prov-db-*, prov-proxy-*) or of the app's own configuration (prov-app-*),
// as written there; a CDC link is not provisioned here and has none.
type InventoryItem struct {
	Cluster       string   `json:"cluster"`
	Kind          string   `json:"kind"` // database | proxy | app | cdc
	Id            string   `json:"id"`
	Name          string   `json:"name"`
	Host          string   `json:"host"`
	Port          string   `json:"port"`
	Engine        string   `json:"engine"` // database flavor, proxy type, app type, CDC plugin
	Version       string   `json:"version"`
	State         string   `json:"state"`
	PrevState     string   `json:"prevState"`
	IsMaintenance bool     `json:"isMaintenance"`
	CpuCores      string   `json:"cpuCores"`
	Memory        string   `json:"memory"`   // MB
	DiskSize      string   `json:"diskSize"` // GB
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
				it.CpuCores, it.Memory, it.DiskSize = conf.ProvCores, conf.ProvMem, conf.ProvDisk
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
			it.CpuCores, it.Memory, it.DiskSize = conf.ProvProxCores, conf.ProvProxMem, conf.ProvProxDisk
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
		it.CpuCores, it.Memory, it.DiskSize = c.ProvAppCpuCores, c.ProvAppMem, c.ProvAppDisk
	}
	return it
}
