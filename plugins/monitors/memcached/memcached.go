// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package memcached is the product monitor of Memcached (app-monitor-mode = memcached), over the
// text protocol's "stats" (gomemcache does not expose it). Every read under the check's deadline.
package memcached

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/plugins/monitors"
)

func init() { monitors.Register(Monitor{}) }

// Monitor is the memcached product monitor.
type Monitor struct{}

func (Monitor) Product() string          { return "memcached" }
func (Monitor) ConfiguratorType() string { return configurator.TypeMemcached }

// Graphs: what the Graphs page draws of a memcached app.
func (Monitor) Graphs() []monitors.Graph {
	return []monitors.Graph{
		{Key: "used_memory", Label: "Used", Chart: "Memory", Unit: monitors.GraphUnitBytes},
		{Key: "maxmemory", Label: "Limit", Chart: "Memory", Unit: monitors.GraphUnitBytes},
		{Key: "ops_per_sec", Label: "Commands", Chart: "Commands", Unit: "commands/s"},
		{Key: "get_hits", Label: "Hits", Chart: "Gets", Unit: "gets", Counter: true},
		{Key: "get_misses", Label: "Misses", Chart: "Gets", Unit: "gets", Counter: true},
		{Key: "hit_ratio", Label: "Hit ratio", Chart: "Hit ratio", Unit: monitors.GraphUnitPercent},
		{Key: "curr_items", Label: "Items", Chart: "Items", Unit: "items"},
		{Key: "evicted_keys", Label: "Evicted", Chart: "Evictions", Unit: "items", Counter: true},
		{Key: "connected_clients", Label: "Connections", Chart: "Connections", Unit: "connections"},
	}
}

// maxStatLines bounds the lines read from one "stats" reply.
const maxStatLines = 512

// Refresh reads "stats".
func (Monitor) Refresh(ctx context.Context, t monitors.Target) (*monitors.Status, error) {
	stats, err := readStatsFrom(ctx, t)
	if err != nil {
		return nil, err
	}
	return statusFromStats(stats, t.Prev), nil
}

func readStatsFrom(ctx context.Context, t monitors.Target) (map[string]string, error) {
	d := net.Dialer{}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(t.Host, t.Port))
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		conn.SetDeadline(dl)
	}
	if _, err := conn.Write([]byte("stats\r\n")); err != nil {
		return nil, err
	}
	return ReadStats(bufio.NewReader(conn))
}

// ReadStats reads "STAT k v" lines up to END.
func ReadStats(r *bufio.Reader) (map[string]string, error) {
	out := map[string]string{}
	for i := 0; i < maxStatLines; i++ {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "END":
			return out, nil
		case strings.HasPrefix(line, "STAT "):
			f := strings.SplitN(line[5:], " ", 2)
			if len(f) == 2 {
				out[f[0]] = f[1]
			}
		case strings.Contains(line, "ERROR"):
			return nil, fmt.Errorf("stats: %s", line)
		}
	}
	return nil, errors.New("stats: reply too long")
}

// statusFromStats builds the status of what "stats" returned (its findings are the Checks'). Pure.
func statusFromStats(s map[string]string, prev *monitors.Status) *monitors.Status {
	st := &monitors.Status{Flavor: "memcached", Version: s["version"], Role: monitors.RoleStandalone, Values: map[string]string{}, Counters: map[string]int64{}, Observed: s}
	put := func(k, v string) {
		if v != "" {
			st.Values[k] = v
		}
	}
	for _, k := range []string{"uptime", "curr_items", "curr_connections", "max_connections", "evictions", "rejected_connections", "listen_disabled_num", "get_hits", "get_misses", "threads"} {
		put(k, s[k])
	}
	put("version", st.Version)
	put("flavor", st.Flavor)
	used, max := monitors.InfoInt(s, "bytes"), monitors.InfoInt(s, "limit_maxbytes")
	put("used_memory", strconv.FormatInt(used, 10))
	put("maxmemory", strconv.FormatInt(max, 10))
	put("memory_pct", monitors.Pct(used, max))
	put("connected_clients", s["curr_connections"])
	put("evicted_keys", s["evictions"])
	hits, misses := monitors.InfoInt(s, "get_hits"), monitors.InfoInt(s, "get_misses")
	put("hit_ratio", monitors.Pct(hits, hits+misses))
	cmds := monitors.InfoInt(s, "cmd_get") + monitors.InfoInt(s, "cmd_set")
	st.Counters["cmds"] = cmds
	if prev != nil && !prev.CheckedAt.IsZero() {
		if up, pup := monitors.InfoInt(s, "uptime"), prev.Counters["uptime"]; up > pup && cmds >= prev.Counters["cmds"] {
			put("ops_per_sec", strconv.FormatInt((cmds-prev.Counters["cmds"])/(up-pup), 10))
		}
	}
	evictions := monitors.InfoInt(s, "evictions")
	refused := monitors.InfoInt(s, "rejected_connections") + monitors.InfoInt(s, "listen_disabled_num")
	st.Counters["uptime"], st.Counters["evictions"], st.Counters["refused"] = monitors.InfoInt(s, "uptime"), evictions, refused
	return st
}

// Checks: memory full while evicting, connections refused or near their limit.
func (Monitor) Checks(st *monitors.Status, prev *monitors.Status) []monitors.Finding {
	s, _ := st.Observed.(map[string]string)
	var out []monitors.Finding
	used, max := monitors.InfoInt(s, "bytes"), monitors.InfoInt(s, "limit_maxbytes")
	if d := monitors.Delta(prev, "evictions", st.Counters["evictions"]); d > 0 && max > 0 && used*10 >= max*9 {
		out = append(out, monitors.Finding{Key: monitors.ErrMemory, Severity: "WARN",
			Text: fmt.Sprintf("memory %s of %s (%s%%), %d items evicted since the last check", monitors.HumanBytes(used), monitors.HumanBytes(max), monitors.Pct(used, max), d)})
	}
	conns, maxConns := monitors.InfoInt(s, "curr_connections"), monitors.InfoInt(s, "max_connections")
	if d := monitors.Delta(prev, "refused", st.Counters["refused"]); d > 0 {
		out = append(out, monitors.Finding{Key: monitors.ErrConnections, Severity: "WARN",
			Text: fmt.Sprintf("%d connections refused since the last check (%d of %d open)", d, conns, maxConns)})
	} else if maxConns > 0 && conns*10 >= maxConns*9 {
		out = append(out, monitors.Finding{Key: monitors.ErrConnections, Severity: "WARN",
			Text: fmt.Sprintf("%d of %d connections open", conns, maxConns)})
	}
	return out
}
