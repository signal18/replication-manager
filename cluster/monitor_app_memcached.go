// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"github.com/signal18/replication-manager/cluster/configurator"
	"net"
	"strconv"
	"strings"
)

// monitor_memcached: the product monitor plugin of Memcached (app-monitor-mode = memcached), over
// the text protocol's "stats" (gomemcache does not expose it). Every read under the check's
// deadline.

func init() { registerAppProductMonitor(memcachedProductMonitor{}) }

type memcachedProductMonitor struct{}

func (memcachedProductMonitor) Product() string          { return "memcached" }
func (memcachedProductMonitor) ConfiguratorType() string { return configurator.TypeMemcached }

// Graphs: what the Graphs page draws of a memcached app (monitor_graphs.go).
func (memcachedProductMonitor) Graphs() []MonitorGraph {
	return []MonitorGraph{
		{Key: "used_memory", Label: "Used", Chart: "Memory", Unit: GraphUnitBytes},
		{Key: "maxmemory", Label: "Limit", Chart: "Memory", Unit: GraphUnitBytes},
		{Key: "ops_per_sec", Label: "Commands", Chart: "Commands", Unit: "commands/s"},
		{Key: "get_hits", Label: "Hits", Chart: "Gets", Unit: "gets", Counter: true},
		{Key: "get_misses", Label: "Misses", Chart: "Gets", Unit: "gets", Counter: true},
		{Key: "hit_ratio", Label: "Hit ratio", Chart: "Hit ratio", Unit: GraphUnitPercent},
		{Key: "curr_items", Label: "Items", Chart: "Items", Unit: "items"},
		{Key: "evicted_keys", Label: "Evicted", Chart: "Evictions", Unit: "items", Counter: true},
		{Key: "connected_clients", Label: "Connections", Chart: "Connections", Unit: "connections"},
	}
}

// maxMemcachedStatLines bounds the lines read from one "stats" reply.
const maxMemcachedStatLines = 512

func (memcachedProductMonitor) Check(ctx context.Context, t AppProductTarget) (*AppProductStatus, error) {
	stats, err := memcachedStats(ctx, t)
	if err != nil {
		return nil, err
	}
	return memcachedStatusFromStats(stats, t.Prev), nil
}

func memcachedStats(ctx context.Context, t AppProductTarget) (map[string]string, error) {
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
	return readMemcachedStats(bufio.NewReader(conn))
}

// readMemcachedStats reads "STAT k v" lines up to END.
func readMemcachedStats(r *bufio.Reader) (map[string]string, error) {
	out := map[string]string{}
	for i := 0; i < maxMemcachedStatLines; i++ {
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

// memcachedStatusFromStats builds the status and its findings. Pure, for tests.
func memcachedStatusFromStats(s map[string]string, prev *AppProductStatus) *AppProductStatus {
	st := &AppProductStatus{Flavor: "memcached", Version: s["version"], Role: MonitorRoleStandalone, Values: map[string]string{}, Counters: map[string]int64{}}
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
	used, max := infoInt(s, "bytes"), infoInt(s, "limit_maxbytes")
	put("used_memory", strconv.FormatInt(used, 10))
	put("maxmemory", strconv.FormatInt(max, 10))
	put("memory_pct", productPct(used, max))
	put("connected_clients", s["curr_connections"])
	put("evicted_keys", s["evictions"])
	hits, misses := infoInt(s, "get_hits"), infoInt(s, "get_misses")
	put("hit_ratio", productPct(hits, hits+misses))
	cmds := infoInt(s, "cmd_get") + infoInt(s, "cmd_set")
	st.Counters["cmds"] = cmds
	if prev != nil && !prev.CheckedAt.IsZero() {
		if up, pup := infoInt(s, "uptime"), prev.Counters["uptime"]; up > pup && cmds >= prev.Counters["cmds"] {
			put("ops_per_sec", strconv.FormatInt((cmds-prev.Counters["cmds"])/(up-pup), 10))
		}
	}
	evictions := infoInt(s, "evictions")
	refused := infoInt(s, "rejected_connections") + infoInt(s, "listen_disabled_num")
	st.Counters["uptime"], st.Counters["evictions"], st.Counters["refused"] = infoInt(s, "uptime"), evictions, refused

	if d := productDelta(prev, "evictions", evictions); d > 0 && max > 0 && used*10 >= max*9 {
		st.Findings = append(st.Findings, AppProductFinding{Key: ErrAppProductMemory, Severity: "WARN",
			Text: fmt.Sprintf("memory %s of %s (%s%%), %d items evicted since the last check", productHumanBytes(used), productHumanBytes(max), productPct(used, max), d)})
	}
	conns, maxConns := infoInt(s, "curr_connections"), infoInt(s, "max_connections")
	if d := productDelta(prev, "refused", refused); d > 0 {
		st.Findings = append(st.Findings, AppProductFinding{Key: ErrAppProductConnections, Severity: "WARN",
			Text: fmt.Sprintf("%d connections refused since the last check (%d of %d open)", d, conns, maxConns)})
	} else if maxConns > 0 && conns*10 >= maxConns*9 {
		st.Findings = append(st.Findings, AppProductFinding{Key: ErrAppProductConnections, Severity: "WARN",
			Text: fmt.Sprintf("%d of %d connections open", conns, maxConns)})
	}
	return st
}
