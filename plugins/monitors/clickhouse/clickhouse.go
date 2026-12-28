// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package clickhouse is the product monitor of ClickHouse (app-monitor-mode = clickhouse), over
// its HTTP interface on the app's port (8123, the clickhouse template's): GET /ping, then read-only
// queries of the system tables (a GET query is readonly on the server side): the version and uptime,
// the memory the server tracks against its max_server_memory_usage, the merges running, the active
// parts, rows and bytes of the user tables, and the partition with the most active parts. Basic
// authentication with the app's CLICKHOUSE_USER (default "default") and CLICKHOUSE_PASSWORD (never
// logged); every call under the check's deadline (F2), every answer bounded (F4).
//
// Findings: the tracked memory at 90% of the server's limit (workload, WARN: queries refused past
// it); a partition at parts_to_delay_insert (1000 parts: inserts slowed, WARN) or at
// parts_to_throw_insert (3000: inserts refused, ERROR), in the HA view (APPERR021): the merges do
// not keep up with the inserts.
package clickhouse

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/plugins/monitors"
)

func init() { monitors.Register(Monitor{}) }

// Monitor is the clickhouse product monitor.
type Monitor struct{}

func (Monitor) Product() string          { return "clickhouse" }
func (Monitor) ConfiguratorType() string { return configurator.TypeClickHouse }

// Graphs: what the Graphs page draws of a clickhouse app.
func (Monitor) Graphs() []monitors.Graph {
	return []monitors.Graph{
		{Key: "used_memory", Label: "Tracked memory", Chart: "Memory", Unit: monitors.GraphUnitBytes},
		{Key: "maxmemory", Label: "Server limit", Chart: "Memory", Unit: monitors.GraphUnitBytes},
		{Key: "queries", Label: "Queries running", Chart: "Queries and merges", Unit: "running"},
		{Key: "merges", Label: "Merges running", Chart: "Queries and merges", Unit: "running"},
		{Key: "parts", Label: "Active parts", Chart: "Parts", Unit: "parts"},
		{Key: "max_parts", Label: "Max per partition", Chart: "Parts", Unit: "parts"},
		{Key: "rows", Label: "Rows", Chart: "Rows", Unit: "rows"},
		{Key: "store_bytes", Label: "On disk", Chart: "Data size", Unit: monitors.GraphUnitBytes},
		{Key: "replication_queue", Label: "Replication queue", Chart: "Replication queue", Unit: "tasks"},
	}
}

// The bounds of one check (F4) and the MergeTree thresholds read against (the server's defaults).
const (
	maxClickHouseBody       = 1 << 20
	maxClickHouseRows       = 64
	clickhousePartsDelay    = 1000 // parts_to_delay_insert
	clickhousePartsThrow    = 3000 // parts_to_throw_insert
	clickhouseDefaultUser   = "default"
	clickhouseUserTablesSQL = "database NOT IN ('system', 'INFORMATION_SCHEMA', 'information_schema')"
)

// The queries of a check: each answers one row (TabSeparatedWithNames).
var clickhouseCheckQueries = []string{
	"SELECT version() AS version, uptime() AS uptime, (SELECT value FROM system.metrics WHERE metric = 'MemoryTracking') AS memory_used, (SELECT count() FROM system.merges) AS merges, (SELECT value FROM system.metrics WHERE metric = 'Query') AS queries, (SELECT countIf(is_readonly) FROM system.replicas) AS readonly_replicas, (SELECT sum(queue_size) FROM system.replicas) AS replication_queue",
	"SELECT count() AS parts, sum(rows) AS rows, sum(bytes_on_disk) AS bytes, uniqExact(database, table) AS tables FROM system.parts WHERE active AND " + clickhouseUserTablesSQL,
	"SELECT concat(database, '.', table) AS max_parts_table, partition AS max_parts_partition, count() AS max_parts FROM system.parts WHERE active AND " + clickhouseUserTablesSQL + " GROUP BY database, table, partition ORDER BY max_parts DESC LIMIT 1",
}

// clickhouseMemoryLimitQuery: the server's memory limit, in a query of its own (system.server_settings
// is recent: an older server answers the rest).
const clickhouseMemoryLimitQuery = "SELECT value AS memory_limit FROM system.server_settings WHERE name = 'max_server_memory_usage'"

func (Monitor) Refresh(ctx context.Context, t monitors.Target) (*monitors.Status, error) {
	user := t.User
	if user == "" {
		user = clickhouseDefaultUser
	}
	base := "http://" + net.JoinHostPort(t.Host, t.Port)
	get := func(path string) (string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
		if err != nil {
			return "", err
		}
		req.SetBasicAuth(user, t.Password)
		resp, err := monitors.HTTP.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(io.LimitReader(resp.Body, maxClickHouseBody))
		if err != nil {
			return "", err
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return "", fmt.Errorf("authentication refused (check the app's CLICKHOUSE_USER and CLICKHOUSE_PASSWORD)")
		}
		if resp.StatusCode/100 != 2 {
			msg := strings.TrimSpace(string(b))
			if len(msg) > 200 {
				msg = msg[:200]
			}
			return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg)
		}
		return string(b), nil
	}
	if _, err := get("/ping"); err != nil {
		return nil, err
	}
	row := map[string]string{}
	for _, q := range clickhouseCheckQueries {
		body, err := get("/?query=" + url.QueryEscape(q+" FORMAT TabSeparatedWithNames"))
		if err != nil {
			return nil, err
		}
		for k, v := range clickhouseFirstRow(body) {
			row[k] = v
		}
	}
	if body, err := get("/?query=" + url.QueryEscape(clickhouseMemoryLimitQuery+" FORMAT TabSeparatedWithNames")); err == nil {
		for k, v := range clickhouseFirstRow(body) {
			row[k] = v
		}
	}
	return clickhouseStatusFrom(row), nil
}

// clickhouseFirstRow reads the first row of a TabSeparatedWithNames answer as name -> value.
func clickhouseFirstRow(body string) map[string]string {
	out := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(body))
	var names []string
	for n := 0; sc.Scan() && n < maxClickHouseRows; n++ {
		fields := strings.Split(sc.Text(), "\t")
		if names == nil {
			names = fields
			continue
		}
		for i, name := range names {
			if i < len(fields) {
				out[name] = fields[i]
			}
		}
		break
	}
	return out
}

// clickhouseStatusFrom builds the status from the values read (its findings are the Checks').
// Pure, for tests.
func clickhouseStatusFrom(row map[string]string) *monitors.Status {
	st := &monitors.Status{Flavor: "clickhouse", Version: row["version"], Role: monitors.RoleStandalone, Values: map[string]string{}, Counters: map[string]int64{}, Observed: row}
	put := func(k, v string) {
		if v != "" && v != `\N` {
			st.Values[k] = v
		}
	}
	num := func(k string) int64 { return monitors.InfoInt(row, k) }
	put("version", st.Version)
	put("flavor", st.Flavor)
	for _, k := range []string{"uptime", "merges", "queries", "parts", "rows", "tables", "max_parts", "max_parts_table", "max_parts_partition", "readonly_replicas", "replication_queue"} {
		put(k, row[k])
	}
	used, limit := num("memory_used"), num("memory_limit")
	put("used_memory", row["memory_used"])
	if limit > 0 {
		put("maxmemory", strconv.FormatInt(limit, 10))
		put("memory_pct", monitors.Pct(used, limit))
	}
	put("store_bytes", row["bytes"])
	if monitors.InfoInt(row, "readonly_replicas") > 0 {
		// a replicated table read only (its coordination lost): its inserts are refused
		st.Status = "READONLY"
	}
	return st
}

// Checks: memory near its limit, too many active parts in a partition (inserts slowed, then
// refused), a replicated table read only. One finding per key: the read only one, last, is the
// graver.
func (Monitor) Checks(st *monitors.Status, prev *monitors.Status) []monitors.Finding {
	row, _ := st.Observed.(map[string]string)
	num := func(k string) int64 { return monitors.InfoInt(row, k) }
	used, limit := num("memory_used"), num("memory_limit")
	var out []monitors.Finding
	if limit > 0 && used*10 >= limit*9 {
		out = append(out, monitors.Finding{Key: monitors.ErrMemory, Severity: "WARN",
			Text: fmt.Sprintf("memory %s of %s (%s%%): the server refuses the queries that pass its limit", monitors.HumanBytes(used), monitors.HumanBytes(limit), monitors.Pct(used, limit))})
	}
	if parts := num("max_parts"); parts >= clickhousePartsDelay {
		sev, what := "WARN", "inserts slowed (parts_to_delay_insert)"
		if parts >= clickhousePartsThrow {
			sev, what = "ERROR", "inserts refused (parts_to_throw_insert)"
		}
		out = append(out, monitors.Finding{Key: monitors.ErrHealth, Severity: sev,
			Text: fmt.Sprintf("%d active parts in partition %s of %s, %d merges running: %s", parts, row["max_parts_partition"], row["max_parts_table"], num("merges"), what)})
	}
	if ro := num("readonly_replicas"); ro > 0 {
		out = append(out, monitors.Finding{Key: monitors.ErrHealth, Severity: "ERROR",
			Text: fmt.Sprintf("%d replicated table(s) read only (Keeper unreachable or metadata lost): their inserts are refused", ro)})
	}
	return out
}
