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

// MonitorGraph, MonitorGraphs and the units are the graphite package's (graphite/graphs.go),
// which the proxies of plugins/proxies read too.
type (
	MonitorGraph  = graphite.MonitorGraph
	MonitorGraphs = graphite.MonitorGraphs
)

const (
	GraphUnitBytes   = graphite.GraphUnitBytes
	GraphUnitPercent = graphite.GraphUnitPercent
	GraphUnitSeconds = graphite.GraphUnitSeconds
	GraphUnitBool    = graphite.GraphUnitBool
)

// maxMonitorGraphs bounds the values one monitor may graph: its series in carbon per object (F4).
const maxMonitorGraphs = 24

// appGraphitePath: where an app's product values are in carbon, app.<cluster>.<app>, the cluster
// raw as in apu.<cluster>.<app> (the page splices the same string), the app name sanitised by the
// one compute token replacer.
func appGraphitePath(clusterName, appName string) string {
	return "app." + clusterName + "." + GraphiteToken(appName)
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
