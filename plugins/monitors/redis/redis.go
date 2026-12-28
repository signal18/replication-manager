// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package redis is the product monitor of Valkey and Redis (app-monitor-mode = redis). A
// minimal RESP client (AUTH, INFO), no dependency; every read under the check's deadline.
package redis

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/plugins/monitors"

	"github.com/signal18/replication-manager/utils/resp"
)

func init() { monitors.Register(Monitor{}) }

// Monitor is the redis product monitor.
type Monitor struct{}

func (Monitor) Product() string          { return "redis" }
func (Monitor) ConfiguratorType() string { return configurator.TypeValkey }

// Graphs: what the Graphs page draws of a redis app.
func (Monitor) Graphs() []monitors.Graph {
	return []monitors.Graph{
		{Key: "used_memory", Label: "Used", Chart: "Memory", Unit: monitors.GraphUnitBytes},
		{Key: "maxmemory", Label: "Limit", Chart: "Memory", Unit: monitors.GraphUnitBytes},
		{Key: "ops_per_sec", Label: "Commands", Chart: "Commands", Unit: "commands/s"},
		{Key: "keyspace_hits", Label: "Hits", Chart: "Key lookups", Unit: "lookups", Counter: true},
		{Key: "keyspace_misses", Label: "Misses", Chart: "Key lookups", Unit: "lookups", Counter: true},
		{Key: "hit_ratio", Label: "Hit ratio", Chart: "Hit ratio", Unit: monitors.GraphUnitPercent},
		{Key: "keys", Label: "Keys", Chart: "Keys", Unit: "keys"},
		{Key: "evicted_keys", Label: "Evicted", Chart: "Evicted and expired", Unit: "keys", Counter: true},
		{Key: "expired_keys", Label: "Expired", Chart: "Evicted and expired", Unit: "keys", Counter: true},
		{Key: "connected_clients", Label: "Connected", Chart: "Clients", Unit: "clients"},
		{Key: "blocked_clients", Label: "Blocked", Chart: "Clients", Unit: "clients"},
		{Key: "replication_offset_lag", Label: "Replica lag", Chart: "Replication lag", Unit: monitors.GraphUnitBytes},
	}
}

// maxRedisReply bounds one reply read (INFO is a few KiB).
const maxRedisReply = 1 << 20

// errRedisAuth: the server refused the password, or asked for one: the text never carries it.
var errRedisAuth = errors.New("authentication refused")

func (Monitor) Refresh(ctx context.Context, t monitors.Target) (*monitors.Status, error) {
	info, err := redisInfo(ctx, t)
	if err != nil {
		return nil, err
	}
	return redisStatusFromInfo(parseRedisInfo(info)), nil
}

// redisInfo connects, authenticates when a password is set, and returns the INFO text.
func redisInfo(ctx context.Context, t monitors.Target) (string, error) {
	d := net.Dialer{}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(t.Host, t.Port))
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		conn.SetDeadline(dl)
	}
	r := bufio.NewReader(conn)
	if t.Password != "" {
		if _, err := conn.Write(redisCommand("AUTH", t.Password)); err != nil {
			return "", err
		}
		if _, err := readRedisReply(r); err != nil {
			if isRedisAuthError(err) {
				return "", errRedisAuth
			}
			return "", fmt.Errorf("AUTH: %w", err)
		}
	}
	if _, err := conn.Write(redisCommand("INFO")); err != nil {
		return "", err
	}
	info, err := readRedisReply(r)
	if err != nil {
		if isRedisAuthError(err) {
			return "", fmt.Errorf("%w (the server requires a password: set VALKEY_PASSWORD in the app's secrets)", errRedisAuth)
		}
		return "", fmt.Errorf("INFO: %w", err)
	}
	return info, nil
}

func isRedisAuthError(err error) bool { return resp.IsAuthError(err) }

// redisCommand encodes a command (utils/resp).
func redisCommand(args ...string) []byte { return resp.Command(args...) }

// readRedisReply reads one reply as text (utils/resp): INFO's bulk string, AUTH's +OK.
func readRedisReply(r *bufio.Reader) (string, error) {
	v, err := resp.ReadReply(r, maxRedisReply)
	if err != nil {
		return "", err
	}
	switch x := v.(type) {
	case string:
		return x, nil
	case int64:
		return strconv.FormatInt(x, 10), nil
	case nil:
		return "", nil
	}
	return "", fmt.Errorf("unexpected reply of type %T", v)
}

// parseRedisInfo reads the "key:value" lines of INFO.
func parseRedisInfo(info string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(info, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}
		if i := strings.IndexByte(line, ':'); i > 0 {
			out[line[:i]] = line[i+1:]
		}
	}
	return out
}

// parseRedisFields reads a "k=v,k=v" value (slaveN, dbN).
func parseRedisFields(v string) map[string]string {
	out := map[string]string{}
	for _, kv := range strings.Split(v, ",") {
		if i := strings.IndexByte(kv, '='); i > 0 {
			out[kv[:i]] = kv[i+1:]
		}
	}
	return out
}

// redisStatusFromInfo builds the status from INFO (its findings are the Checks'). Pure, for tests.
func redisStatusFromInfo(info map[string]string) *monitors.Status {
	st := &monitors.Status{Values: map[string]string{}, Counters: map[string]int64{}, Observed: info}
	st.Flavor, st.Version = "redis", info["redis_version"]
	if v := info["valkey_version"]; v != "" {
		st.Flavor, st.Version = "valkey", v
	}
	put := func(k, v string) {
		if v != "" {
			st.Values[k] = v
		}
	}
	for _, k := range []string{"uptime_in_seconds", "connected_clients", "blocked_clients", "maxmemory_policy", "mem_fragmentation_ratio",
		"evicted_keys", "expired_keys", "rejected_connections", "keyspace_hits", "keyspace_misses",
		"rdb_last_bgsave_status", "rdb_changes_since_last_save", "aof_enabled", "aof_last_write_status", "aof_last_bgrewrite_status",
		"master_link_status", "connected_slaves", "master_repl_offset", "slave_repl_offset", "slave_read_only", "replica_read_only",
		"master_last_io_seconds_ago", "master_sync_in_progress", "loading", "async_loading", "loading_loaded_perc", "loading_eta_seconds"} {
		put(k, info[k])
	}
	put("version", st.Version)
	put("flavor", st.Flavor)
	put("ops_per_sec", info["instantaneous_ops_per_sec"])
	used, max := monitors.InfoInt(info, "used_memory"), monitors.InfoInt(info, "maxmemory")
	put("used_memory", strconv.FormatInt(used, 10))
	put("maxmemory", strconv.FormatInt(max, 10))
	put("memory_pct", monitors.Pct(used, max))
	hits, misses := monitors.InfoInt(info, "keyspace_hits"), monitors.InfoInt(info, "keyspace_misses")
	put("hit_ratio", monitors.Pct(hits, hits+misses))
	if ts := monitors.InfoInt(info, "rdb_last_save_time"); ts > 0 {
		put("rdb_last_save", time.Unix(ts, 0).UTC().Format(time.RFC3339))
	}
	var keys int64
	for k, v := range info {
		if strings.HasPrefix(k, "db") {
			keys += monitors.InfoInt(parseRedisFields(v), "keys")
		}
	}
	put("keys", strconv.FormatInt(keys, 10))
	evicted, rejected := monitors.InfoInt(info, "evicted_keys"), monitors.InfoInt(info, "rejected_connections")
	st.Counters["evicted_keys"], st.Counters["rejected_connections"] = evicted, rejected

	// role and replication
	masterOffset := monitors.InfoInt(info, "master_repl_offset")
	switch info["role"] {
	case "slave", "replica":
		st.Role = monitors.RoleReplica
		link := monitors.Link{Role: "master", Host: info["master_host"], Port: info["master_port"], Status: info["master_link_status"], OffsetLag: -1, LagSeconds: -1}
		if s, ok := info["master_last_io_seconds_ago"]; ok {
			link.LagSeconds, _ = strconv.ParseInt(s, 10, 64)
		}
		st.Links = append(st.Links, link)
	default:
		st.Role = monitors.RoleStandalone
		var maxLag int64
		for i := 0; i < monitors.MaxLinks; i++ {
			v, ok := info[fmt.Sprintf("slave%d", i)]
			if !ok {
				break
			}
			f := parseRedisFields(v)
			lag := masterOffset - monitors.InfoInt(f, "offset")
			if lag < 0 {
				lag = 0
			}
			if lag > maxLag {
				maxLag = lag
			}
			l := monitors.Link{Role: "replica", Host: f["ip"], Port: f["port"], Status: f["state"], OffsetLag: lag, LagSeconds: -1}
			if s, ok := f["lag"]; ok {
				l.LagSeconds, _ = strconv.ParseInt(s, 10, 64)
			}
			st.Links = append(st.Links, l)
		}
		if len(st.Links) > 0 {
			st.Role = monitors.RolePrimary
			put("replication_offset_lag", strconv.FormatInt(maxLag, 10))
		}
	}

	// loading its dataset (RDB or AOF at start, a full sync): it answers but serves no data yet
	if loading(info) {
		st.Status, st.StatusLevel = "LOADING", monitors.StatusWarn
	}
	return st
}

func loading(info map[string]string) bool {
	return info["loading"] == "1" || info["async_loading"] == "1"
}

// Checks: the link to the master down, the dataset loading, persistence failing, memory (no
// limit, or full while evicting or refusing writes), connections rejected.
func (Monitor) Checks(st *monitors.Status, prev *monitors.Status) []monitors.Finding {
	info, _ := st.Observed.(map[string]string)
	var out []monitors.Finding
	if st.Role == monitors.RoleReplica {
		for _, link := range st.Links {
			if link.Role == "master" && link.Status != "up" {
				out = append(out, monitors.Finding{Key: monitors.ErrReplication, Severity: "WARN",
					Text: fmt.Sprintf("link to master %s:%s is %s", link.Host, link.Port, link.Status)})
			}
		}
	}
	if loading(info) {
		out = append(out, monitors.Finding{Key: monitors.ErrHealth, Severity: "WARN",
			Text: fmt.Sprintf("loading its dataset (%s%% loaded, about %s s left): reads and writes wait until it is loaded", info["loading_loaded_perc"], info["loading_eta_seconds"])})
	}
	used, max := monitors.InfoInt(info, "used_memory"), monitors.InfoInt(info, "maxmemory")
	evicted, rejected := st.Counters["evicted_keys"], st.Counters["rejected_connections"]

	// persistence: a failing save leaves the dataset unsaved
	if info["rdb_last_bgsave_status"] == "err" {
		out = append(out, monitors.Finding{Key: monitors.ErrPersistence, Severity: "ERROR",
			Text: fmt.Sprintf("the last background save (RDB) failed, %s changes not saved", info["rdb_changes_since_last_save"])})
	} else if info["aof_enabled"] == "1" && (info["aof_last_write_status"] == "err" || info["aof_last_bgrewrite_status"] == "err") {
		out = append(out, monitors.Finding{Key: monitors.ErrPersistence, Severity: "ERROR",
			Text: fmt.Sprintf("the append-only file is failing (write %s, rewrite %s)", info["aof_last_write_status"], info["aof_last_bgrewrite_status"])})
	}

	// memory
	if max == 0 {
		out = append(out, monitors.Finding{Key: monitors.ErrNoMaxMemory, Severity: "WARN",
			Text: fmt.Sprintf("no maxmemory set (%s used): the dataset can grow to the node's memory; set maxmemory below the app's memory", monitors.HumanBytes(used))})
	} else if used*10 >= max*9 {
		policy := info["maxmemory_policy"]
		if d := monitors.Delta(prev, "evicted_keys", evicted); d > 0 || policy == "noeviction" {
			what := fmt.Sprintf("%d keys evicted since the last check", d)
			if policy == "noeviction" {
				what = "policy noeviction: writes are refused once full"
			}
			out = append(out, monitors.Finding{Key: monitors.ErrMemory, Severity: "WARN",
				Text: fmt.Sprintf("memory %s of %s (%s%%), %s", monitors.HumanBytes(used), monitors.HumanBytes(max), monitors.Pct(used, max), what)})
		}
	}
	if d := monitors.Delta(prev, "rejected_connections", rejected); d > 0 {
		out = append(out, monitors.Finding{Key: monitors.ErrConnections, Severity: "WARN",
			Text: fmt.Sprintf("%d connections rejected since the last check (maxclients reached)", d)})
	}
	return out
}
