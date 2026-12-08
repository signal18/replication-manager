// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

// MonitorBase is what every monitored object shares (MONITOR_PLUGIN.md): its identity, its state
// and previous state, its failure count, its placement. A kind embeds it and adds its family's work;
// its fields are promoted, so the JSON the GUI reads keeps their names. monitor_rdbms (ServerMonitor)
// keeps its own copies of these fields until the 3.1 backports stop, then embeds it too.
type MonitorBase struct {
	MonitorKind          string   `json:"kind"`
	Id                   string   `json:"id"`
	Name                 string   `json:"name"`
	URL                  string   `json:"url"`
	Host                 string   `json:"host"`
	Port                 string   `json:"port"`
	State                string   `json:"state"`
	PrevState            string   `json:"prevState"`
	FailCount            int      `json:"failCount"`
	FailSuspectHeartbeat int64    `json:"failSuspectHeartbeat"`
	ServiceName          string   `json:"serviceName,omitempty"`
	Agent                string   `json:"agent,omitempty"`
	ClusterGroup         *Cluster `json:"-"`
}

func (b *MonitorBase) Kind() string { return b.MonitorKind }

// ConfiguratorType: a row or a link has no configurator of its own.
func (b *MonitorBase) ConfiguratorType() string { return "" }
func (b *MonitorBase) GetId() string            { return b.Id }
func (b *MonitorBase) GetName() string          { return b.Name }
func (b *MonitorBase) GetHost() string          { return b.Host }
func (b *MonitorBase) GetPort() string          { return b.Port }
func (b *MonitorBase) GetURL() string           { return b.URL }
func (b *MonitorBase) GetState() string         { return b.State }
func (b *MonitorBase) GetPrevState() string     { return b.PrevState }
func (b *MonitorBase) GetServiceName() string   { return b.ServiceName }
func (b *MonitorBase) GetAgent() string         { return b.Agent }

// setState moves the object to state, its previous state kept (the transition the GUI and the
// states read).
func (b *MonitorBase) setState(state string) {
	if b.State != state {
		b.PrevState = b.State
	}
	b.State = state
}
