// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/graphite"
)

// The graphs of a monitored object (MONITOR_PLUGIN.md, "Graphs of a monitor"): each monitor
// declares which keys of its status it draws on the cluster's Monitoring > Graphs page, with
// their unit and whether a key is a counter (drawn as its rate) or a level. The page draws any
// monitor from its declaration alone: no page code per product (T2, T7).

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

// maxMonitorGraphs bounds the values one monitor may graph: its series in carbon per object (F4).
const maxMonitorGraphs = 24

// appGraphitePath: where an app's product values are in carbon, app.<cluster>.<app>, the cluster
// raw as in apu.<cluster>.<app> (the page splices the same string), the app name sanitised by the
// one compute token replacer.
func appGraphitePath(clusterName, appName string) string {
	return "app." + clusterName + "." + GraphiteComputeToken(appName)
}

// productGraphs: the graphs the product monitor declares, capped (F4).
func productGraphs(m AppProductMonitor) []MonitorGraph {
	g := m.Graphs()
	if len(g) > maxMonitorGraphs {
		g = g[:maxMonitorGraphs]
	}
	return g
}

// graphValue: a status value as a graphite number: a number as read, true/false as 1/0, false
// for anything else (a word, a date: not graphed).
func graphValue(v string) (string, bool) {
	v = strings.TrimSpace(v)
	switch strings.ToLower(v) {
	case "true", "yes":
		return "1", true
	case "false", "no":
		return "0", true
	}
	if _, err := strconv.ParseFloat(v, 64); err != nil || v == "" {
		return "", false
	}
	return v, true
}

// productGraphMetrics: the series of one product check, the declared keys present in its values
// and nothing else: a fixed key count per app (F4), never a per-table or per-index key. A counter
// is sent as its rate per second since the previous check (prev), nothing the first time, after a
// failed check or after a restart (the total went back).
func productGraphMetrics(path string, graphs []MonitorGraph, prev, st *AppProductStatus) []graphite.Metric {
	var out []graphite.Metric
	ts := st.CheckedAt.Unix()
	for _, g := range graphs {
		v, ok := graphValue(st.Values[g.Key])
		if !ok {
			continue
		}
		if g.Counter {
			if prev == nil || prev.Values == nil || !st.CheckedAt.After(prev.CheckedAt) {
				continue
			}
			p, ok := graphValue(prev.Values[g.Key])
			if !ok {
				continue
			}
			cur, _ := strconv.ParseFloat(v, 64)
			was, _ := strconv.ParseFloat(p, 64)
			if cur < was {
				continue
			}
			v = strconv.FormatFloat((cur-was)/st.CheckedAt.Sub(prev.CheckedAt).Seconds(), 'f', 3, 64)
		}
		out = append(out, graphite.NewMetric(fmt.Sprintf("%s.%s", path, g.Key), v, ts))
	}
	return out
}

// GraphsOf: an app's graphs, nil for an app without a product monitor (nothing to draw).
func (app *App) GraphsOf() *MonitorGraphs {
	m, ok := app.appProductMonitorFor()
	if !ok || app.ClusterGroup == nil {
		return nil
	}
	g := productGraphs(m)
	if len(g) == 0 {
		return nil
	}
	return &MonitorGraphs{Path: appGraphitePath(app.ClusterGroup.Name, app.Name), Metrics: g, Rates: true}
}

// proxyGraphs: what every proxy draws, from the backend rows it reports (FetchStats,
// proxy.<type><id>.<rw|ro>-<backend>.<key>): bytes to and from its backends are counters, the
// connections a level summed over the backends, the latency the worst backend's.
var proxyGraphs = []MonitorGraph{
	{Key: "bytes_send", Label: "Sent to backends", Chart: "Traffic", Unit: GraphUnitBytes, Counter: true},
	{Key: "bytes_received", Label: "Received from backends", Chart: "Traffic", Unit: GraphUnitBytes, Counter: true},
	{Key: "connections", Label: "Backend connections", Chart: "Connections", Unit: "connections", Aggregate: "sum"},
	{Key: "latency", Label: "Worst backend latency", Chart: "Latency", Unit: "as reported", Aggregate: "max"},
}

// GraphsOf: a proxy's graphs: its series under proxy.<type><id>, one per backend.
func (proxy *Proxy) GraphsOf() *MonitorGraphs {
	return &MonitorGraphs{Path: "proxy." + proxy.Type + proxy.Id + ".*", Metrics: proxyGraphs}
}
