// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"github.com/signal18/replication-manager/cluster/configurator"
	"regexp"
	"sort"
	"strconv"

	"github.com/signal18/replication-manager/router/sphinx"
)

// monitor_manticore: the product monitor plugin of Manticore Search (app-monitor-mode = manticore),
// over SphinxQL (its MySQL protocol, port 9306) with the existing client (router/sphinx): SHOW
// STATUS, SHOW TABLES and each table's SHOW TABLE <t> STATUS, under the client's connect and
// read timeouts and the check's deadline. A Manticore app is fed by a CDC index of its cluster
// (repl-mariadb-manticore-cdc, CDC_CORE.md "Sphinx and Manticore"); that link shows with the
// cluster's replication plugins, not as a link of the product.

func init() { registerAppProductMonitor(manticoreProductMonitor{}) }

type manticoreProductMonitor struct{}

func (manticoreProductMonitor) Product() string          { return "manticore" }
func (manticoreProductMonitor) ConfiguratorType() string { return configurator.TypeManticore }

// Graphs: what the Graphs page draws of a manticore app (monitor_graphs.go).
func (manticoreProductMonitor) Graphs() []MonitorGraph {
	return []MonitorGraph{
		{Key: "queries", Label: "Queries", Chart: "Queries", Unit: "queries", Counter: true},
		{Key: "connections", Label: "Connections", Chart: "Connections", Unit: "connections", Counter: true},
		{Key: "documents", Label: "Documents", Chart: "Documents", Unit: "documents"},
		{Key: "disk_bytes", Label: "On disk", Chart: "Index size", Unit: GraphUnitBytes},
		{Key: "ram_bytes", Label: "In memory", Chart: "Index size", Unit: GraphUnitBytes},
	}
}

// maxManticoreTables bounds the tables one check reads the status of (F4).
const maxManticoreTables = 16

var manticoreTableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (manticoreProductMonitor) Check(ctx context.Context, t AppProductTarget) (*AppProductStatus, error) {
	type result struct {
		st  *AppProductStatus
		err error
	}
	done := make(chan result, 1)
	go func() {
		c := sphinx.SphinxSQL{Host: t.Host, Port: t.Port, Password: t.Password}
		if err := c.Connect(); err != nil {
			done <- result{nil, err}
			return
		}
		defer c.Close()
		status, err := c.GetStatus()
		if err != nil {
			done <- result{nil, err}
			return
		}
		tables, _ := c.GetIndexes()
		var names []string
		for n := range tables {
			if manticoreTableName.MatchString(n) {
				names = append(names, n)
			}
		}
		sort.Strings(names)
		if len(names) > maxManticoreTables {
			names = names[:maxManticoreTables]
		}
		per := map[string]map[string]string{}
		for _, n := range names {
			if s, err := c.GetTableStatus(n); err == nil {
				per[n] = s
			}
		}
		done <- result{manticoreStatusFrom(status, len(tables), names, per, t.Prev), nil}
	}()
	select {
	case r := <-done:
		return r.st, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// manticoreStatusFrom builds the status: the server's counters, the number of tables, and per
// table (at most maxManticoreTables) its documents, disk and RAM bytes. Pure, for tests.
func manticoreStatusFrom(s map[string]string, ntables int, names []string, per map[string]map[string]string, prev *AppProductStatus) *AppProductStatus {
	st := &AppProductStatus{Flavor: "manticore", Version: s["version"], Role: MonitorRoleStandalone, Values: map[string]string{}, Counters: map[string]int64{}}
	put := func(k, v string) {
		if v != "" {
			st.Values[k] = v
		}
	}
	put("version", st.Version)
	put("flavor", st.Flavor)
	for _, k := range []string{"uptime", "connections", "queries", "workers_total", "query_wall", "avg_query_wall"} {
		put(k, s[k])
	}
	put("tables", strconv.Itoa(ntables))
	var docs, disk, ram int64
	for _, n := range names {
		ts := per[n]
		if ts == nil {
			continue
		}
		put("table_"+n+"_documents", ts["indexed_documents"])
		put("table_"+n+"_disk_bytes", ts["disk_bytes"])
		put("table_"+n+"_ram_bytes", ts["ram_bytes"])
		docs += infoInt(ts, "indexed_documents")
		disk += infoInt(ts, "disk_bytes")
		ram += infoInt(ts, "ram_bytes")
	}
	put("documents", strconv.FormatInt(docs, 10))
	put("disk_bytes", strconv.FormatInt(disk, 10))
	put("ram_bytes", strconv.FormatInt(ram, 10))
	queries := infoInt(s, "queries")
	st.Counters["queries"], st.Counters["uptime"] = queries, infoInt(s, "uptime")
	if prev != nil && !prev.CheckedAt.IsZero() {
		if up, pup := st.Counters["uptime"], prev.Counters["uptime"]; up > pup && queries >= prev.Counters["queries"] {
			put("queries_per_sec", strconv.FormatInt((queries-prev.Counters["queries"])/(up-pup), 10))
		}
	}
	return st
}
