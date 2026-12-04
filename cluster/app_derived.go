// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"sort"
	"strings"
)

// The members of a cluster as apps (APP_CONFIG_SECTION.md, "Derived apps"): the cluster's repman
// config is the cluster view (topology, workflows, links, plan, alerts, ACLs) and the defaults of
// its members (prov-db-*, prov-proxy-*, credentials, orchestrator, agents); each member is the
// cluster's defaults + its app's template + its overrides. Step 1: every database server and
// every proxy is shown as an app DERIVED at read time from what the cluster renders today. It is
// a view: never written (no section entry, no apps/ file, nothing in /etc), never in the app list
// (cluster.Apps), so never checked by the apps' loop, never provisioned, refreshed or resized
// through it; the servers stay monitored by their ServerMonitor, the proxies by their proxy
// monitor. Step 2 (writing the entries) is described in the technical doc only.

// DerivedAppTemplateDatabase and DerivedAppTemplateProxy prefix the implicit template of a
// member: rdbms/<flavor>, proxy/<type>.
const (
	DerivedAppTemplateDatabase = "rdbms/"
	DerivedAppTemplateProxy    = "proxy/"
)

// DerivedAppPlan is a member's plan in the model of an app's: its size in the prov-app-* fields
// (memory in MB, cores, disk in GB), the units it reserves and the units it consumes, both read
// from the cluster's ledger. A database member's plan is the cluster's (prov-db-*), which wins
// over any template size; a proxy's is prov-proxy-*.
type DerivedAppPlan struct {
	Unit         string  `json:"unit"` // DBU (database) or APU (proxy)
	Memory       string  `json:"provAppMemory"`
	Cores        string  `json:"provAppCpuCores"`
	Disk         string  `json:"provAppDiskSize"`
	Planned      float64 `json:"planned"`                // units reserved, from the ledger
	Consumed     float64 `json:"consumed"`               // units consumed, from the ledger; 0 unmeasured
	ConsumedSeen bool    `json:"consumedSeen"`           // a consumption reading exists
	Source       string  `json:"source"`                 // the settings the plan comes from
	Binding      string  `json:"binding,omitempty"`      // the axis the plan's units follow
	PlanUnitsCap float64 `json:"planUnitsCap,omitempty"` // the cluster plan's share for one member (DBU)
}

// DerivedAppSetting is a setting of a member: its key and the value the member gets.
type DerivedAppSetting struct {
	Key   string `json:"key"`
	Value string `json:"value"`
	// Default: the cluster's value, set when the member's differs (an override)
	Default string `json:"default,omitempty"`
}

// DerivedApp is a database server or a proxy shown as an app, read-only.
type DerivedApp struct {
	Id             string              `json:"id"`
	Name           string              `json:"name"`
	Kind           string              `json:"kind"` // database | proxy
	Host           string              `json:"host"`
	Port           string              `json:"port"`
	State          string              `json:"state"`
	Derived        bool                `json:"derived"` // always true: derived from the cluster's config, never written
	Template       string              `json:"provAppTemplate"`
	AppMonitorMode string              `json:"appMonitorMode"` // rdbms | proxy
	Agent          string              `json:"agent"`
	Plan           DerivedAppPlan      `json:"plan"`
	Inherits       []DerivedAppSetting `json:"inherits"`  // the cluster's defaults it takes
	Overrides      []DerivedAppSetting `json:"overrides"` // what is its own, against the defaults
}

// derivedFlavor is the flavor part of a database member's implicit template: the flavor the
// server reports, else the image's name, else the cluster's engine.
func (cluster *Cluster) derivedFlavor(server *ServerMonitor) string {
	if server != nil && server.DBVersion != nil && server.DBVersion.Flavor != "" {
		return strings.ToLower(server.DBVersion.Flavor)
	}
	img := strings.ToLower(strings.TrimSpace(cluster.Conf.ProvDbImg))
	if i := strings.LastIndex(img, "/"); i >= 0 {
		img = img[i+1:]
	}
	if i := strings.IndexAny(img, ":@"); i >= 0 {
		img = img[:i]
	}
	if img != "" {
		return img
	}
	if server != nil && server.IsPostgreSQLHost() {
		return "postgresql"
	}
	return "mariadb"
}

// derivedAgentOverride: the member runs on one agent of the cluster's list, or on one outside it.
func derivedAgentOverride(key, agent, clusterAgents string) []DerivedAppSetting {
	agent = strings.TrimSpace(agent)
	if agent == "" || agent == strings.TrimSpace(clusterAgents) {
		return nil
	}
	return []DerivedAppSetting{{Key: key, Value: agent, Default: clusterAgents}}
}

// DerivedApps are the cluster's database servers and proxies as apps, derived now from the
// cluster's config and the ledger: read-only, sorted by kind then name.
func (cluster *Cluster) DerivedApps() []DerivedApp {
	if cluster == nil || cluster.Conf == nil {
		return nil
	}
	conf := cluster.Conf
	out := []DerivedApp{}

	dbInherits := []DerivedAppSetting{
		{Key: "prov-db-docker-img", Value: conf.ProvDbImg},
		{Key: "prov-db-memory", Value: conf.ProvMem},
		{Key: "prov-db-cpu-cores", Value: conf.ProvCores},
		{Key: "prov-db-disk-size", Value: conf.ProvDisk},
		{Key: "prov-db-disk-type", Value: conf.ProvDiskType},
		{Key: "prov-db-agents", Value: conf.ProvAgents},
		{Key: "prov-db-tags", Value: conf.ProvTags},
		{Key: "prov-db-service-type", Value: conf.ProvType},
		{Key: "prov-orchestrator", Value: conf.ProvOrchestrator},
	}
	perNode := DBUReading{}
	if cluster.resources != nil {
		perNode = cluster.GetConfigDBUPerNode()
	}
	planShare := cluster.GetPlanDBUPerNode()
	for _, server := range cluster.GetServers() {
		if server == nil {
			continue
		}
		if server.SourceClusterName != "" && server.SourceClusterName != cluster.Name {
			continue // a server of another cluster this one replicates from: that cluster's member
		}
		d := DerivedApp{
			Id:             server.Id,
			Name:           server.Name,
			Kind:           "database",
			Host:           server.Host,
			Port:           server.Port,
			State:          server.GetState(),
			Derived:        true,
			Template:       DerivedAppTemplateDatabase + cluster.derivedFlavor(server),
			AppMonitorMode: "rdbms",
			Agent:          server.Agent,
			Inherits:       dbInherits,
			Overrides:      derivedAgentOverride("prov-db-agents", server.Agent, conf.ProvAgents),
			Plan: DerivedAppPlan{
				Unit:         "DBU",
				Memory:       conf.ProvMem,
				Cores:        conf.ProvCores,
				Disk:         conf.ProvDisk,
				Planned:      perNode.Dbu,
				Binding:      perNode.Binding,
				PlanUnitsCap: planShare.Dbu,
				Source:       "prov-db-* (the cluster plan wins over any template size)",
			},
		}
		// the ledger's copy, read under its lock: never the monitor's own field (F2)
		if cluster.resources != nil {
			if c := cluster.resources.GetConsumed(ResourceKey{Cluster: cluster.Name, Server: server.URL}); c != nil {
				d.Plan.Consumed, d.Plan.ConsumedSeen = c.Dbu, true
			}
		}
		if d.Overrides == nil {
			d.Overrides = []DerivedAppSetting{}
		}
		out = append(out, d)
	}

	prxInherits := []DerivedAppSetting{
		{Key: "prov-proxy-memory", Value: conf.ProvProxMem},
		{Key: "prov-proxy-cpu-cores", Value: conf.ProvProxCores},
		{Key: "prov-proxy-disk-size", Value: conf.ProvProxDisk},
		{Key: "prov-proxy-disk-type", Value: conf.ProvProxDiskType},
		{Key: "prov-proxy-agents", Value: conf.ProvProxAgents},
		{Key: "prov-proxy-service-type", Value: conf.ProvProxType},
		{Key: "prov-orchestrator", Value: conf.ProvOrchestrator},
	}
	for _, prx := range cluster.GetProxies() {
		if prx == nil {
			continue
		}
		d := DerivedApp{
			Id:             prx.GetId(),
			Name:           prx.GetName(),
			Kind:           "proxy",
			Host:           prx.GetHost(),
			Port:           prx.GetPort(),
			State:          prx.GetState(),
			Derived:        true,
			Template:       DerivedAppTemplateProxy + strings.ToLower(prx.GetType()),
			AppMonitorMode: "proxy",
			Agent:          prx.GetAgent(),
			Inherits:       prxInherits,
			Overrides:      derivedAgentOverride("prov-proxy-agents", prx.GetAgent(), conf.ProvProxAgents),
			Plan: DerivedAppPlan{
				Unit:   "APU",
				Memory: conf.ProvProxMem,
				Cores:  conf.ProvProxCores,
				Disk:   conf.ProvProxDisk,
				Source: "prov-proxy-*",
			},
		}
		if cluster.resources != nil {
			k := AppKey{Cluster: cluster.Name, App: prx.GetName(), Kind: KindProxy}
			if p := cluster.resources.GetAppPlan(k); p != nil {
				d.Plan.Planned, d.Plan.Binding = p.Apu, p.Binding
			}
			if c := cluster.resources.GetAppConsumed(k); c != nil {
				d.Plan.Consumed, d.Plan.ConsumedSeen = c.Apu, true
			}
		}
		if d.Overrides == nil {
			d.Overrides = []DerivedAppSetting{}
		}
		out = append(out, d)
	}

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Name < out[j].Name
	})
	return out
}
