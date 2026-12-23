// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package graphite

import "strings"

// The graphs of a monitored object (MONITOR_PLUGIN.md, "Graphs of a monitor"): each monitor
// declares which keys of its status it draws on the cluster's Monitoring > Graphs page, with
// their unit and whether a key is a counter (drawn as its rate) or a level. The page draws any
// monitor from its declaration alone: no page code per product (T2, T7). The cluster's
// monitors and the proxies of plugins/proxies declare theirs with these types.

// MonitorGraph is one value a monitor draws.
type MonitorGraph struct {
	// Key: the key of its status values, also the last segment of its graphite series
	Key string `json:"key"`
	// Label: the line's name on its chart
	Label string `json:"label"`
	// Chart: the chart the line is drawn on; the keys with the same chart share it (and its unit)
	Chart string `json:"chart"`
	// Unit: bytes, percent, seconds, or a plain word (documents, connections...); a counter's
	// rate is its unit per second
	Unit string `json:"unit"`
	// Counter: a total that only grows (queries served, keys evicted): drawn as its rate per
	// second, summed over the members. A level (memory used, documents held) is drawn per member.
	Counter bool `json:"counter"`
	// Aggregate: how the several series of ONE member fold into one line ("sum" or "max", "max"
	// when empty): a proxy reports its connections per backend (summed), its latency per backend
	// (the worst). An app has one series per key: no fold.
	Aggregate string `json:"aggregate,omitempty"`
}

// MonitorGraphs is what the Graphs page reads for one monitored object: the graphite path its
// series live under (<path>.<key>, a wildcard segment allowed: a proxy's backends) and the
// values it draws.
type MonitorGraphs struct {
	Path    string         `json:"path"`
	Metrics []MonitorGraph `json:"metrics"`
	// Rates: the counters' series already hold their rate per second, computed by repman between
	// two checks (an app, checked once a minute: carbon's perSecond needs two consecutive points of
	// its 10 s grid and would find none); false: they hold the raw total, sampled at every tick,
	// and the page takes its perSecond (a proxy)
	Rates bool `json:"rates"`
}

// The units of a graphed value the page formats itself; any other unit is printed as is.
const (
	GraphUnitBytes   = "bytes"
	GraphUnitPercent = "percent"
	GraphUnitSeconds = "seconds"
	GraphUnitBool    = "bool" // 1 yes, 0 no (a true/false status value is sent as 1/0)
)

// tokenReplacer: what a name may not carry in a graphite path segment, and what replaces it.
var tokenReplacer = strings.NewReplacer("`", "", "?", "", " ", "_", ".", "-", "(", "-", ")", "-", "/", "_", "<", "-", "'", "-", "\"", "-", ":", "-")

// Token is a name as one segment of a graphite path (cluster.GraphiteToken).
func Token(s string) string { return tokenReplacer.Replace(s) }
