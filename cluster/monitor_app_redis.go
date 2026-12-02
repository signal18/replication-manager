// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

// monitor_redis: the product monitor plugin of Valkey and Redis (app-monitor-mode = redis). A
// minimal RESP client (AUTH, INFO), no dependency; every read under the check's deadline.

func init() { registerAppProductMonitor(redisProductMonitor{}) }

type redisProductMonitor struct{}

func (redisProductMonitor) Product() string { return "redis" }

// Replicates: Redis/Valkey replication is read as the app's replication links (Replicator).
func (redisProductMonitor) Replicates() bool { return true }

// maxRedisReply bounds one reply read (INFO is a few KiB).
const maxRedisReply = 1 << 20

// errRedisAuth: the server refused the password, or asked for one: the text never carries it.
var errRedisAuth = errors.New("authentication refused")

func (redisProductMonitor) Check(ctx context.Context, t AppProductTarget) (*AppProductStatus, error) {
	info, err := redisInfo(ctx, t)
	if err != nil {
		return nil, err
	}
	return redisStatusFromInfo(parseRedisInfo(info), t.Prev), nil
}

// redisInfo connects, authenticates when a password is set, and returns the INFO text.
func redisInfo(ctx context.Context, t AppProductTarget) (string, error) {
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

func isRedisAuthError(err error) bool {
	s := err.Error()
	return strings.Contains(s, "NOAUTH") || strings.Contains(s, "WRONGPASS") || strings.Contains(s, "invalid password") || strings.Contains(s, "invalid username-password")
}

// redisCommand encodes a command as a RESP array of bulk strings.
func redisCommand(args ...string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(a), a)
	}
	return []byte(b.String())
}

// redisServerError is a "-ERR ..." reply.
type redisServerError string

func (e redisServerError) Error() string { return string(e) }

// readRedisReply reads one simple string, error, integer or bulk string reply.
func readRedisReply(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return "", err
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return "", errors.New("empty reply")
	}
	switch line[0] {
	case '+', ':':
		return line[1:], nil
	case '-':
		return "", redisServerError(line[1:])
	case '$':
		n, err := strconv.Atoi(line[1:])
		if err != nil {
			return "", fmt.Errorf("bad bulk length %q", line)
		}
		if n < 0 {
			return "", nil
		}
		if n > maxRedisReply {
			return "", fmt.Errorf("reply of %d bytes over the %d limit", n, maxRedisReply)
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return "", err
		}
		return string(buf[:n]), nil
	}
	return "", fmt.Errorf("unexpected reply %q", line)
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

func infoInt(m map[string]string, k string) int64 {
	v, _ := strconv.ParseInt(strings.TrimSpace(m[k]), 10, 64)
	return v
}

// redisStatusFromInfo builds the status and its findings from INFO. Pure, for tests.
func redisStatusFromInfo(info map[string]string, prev *AppProductStatus) *AppProductStatus {
	st := &AppProductStatus{Values: map[string]string{}, Counters: map[string]int64{}}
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
		"master_last_io_seconds_ago", "master_sync_in_progress"} {
		put(k, info[k])
	}
	put("version", st.Version)
	put("flavor", st.Flavor)
	put("ops_per_sec", info["instantaneous_ops_per_sec"])
	used, max := infoInt(info, "used_memory"), infoInt(info, "maxmemory")
	put("used_memory", strconv.FormatInt(used, 10))
	put("maxmemory", strconv.FormatInt(max, 10))
	put("memory_pct", productPct(used, max))
	hits, misses := infoInt(info, "keyspace_hits"), infoInt(info, "keyspace_misses")
	put("hit_ratio", productPct(hits, hits+misses))
	if ts := infoInt(info, "rdb_last_save_time"); ts > 0 {
		put("rdb_last_save", time.Unix(ts, 0).UTC().Format(time.RFC3339))
	}
	var keys int64
	for k, v := range info {
		if strings.HasPrefix(k, "db") {
			keys += infoInt(parseRedisFields(v), "keys")
		}
	}
	put("keys", strconv.FormatInt(keys, 10))
	evicted, rejected := infoInt(info, "evicted_keys"), infoInt(info, "rejected_connections")
	st.Counters["evicted_keys"], st.Counters["rejected_connections"] = evicted, rejected

	// role and replication
	masterOffset := infoInt(info, "master_repl_offset")
	switch info["role"] {
	case "slave", "replica":
		st.Role = MonitorRoleReplica
		link := AppProductLink{Role: "master", Host: info["master_host"], Port: info["master_port"], Status: info["master_link_status"], OffsetLag: -1, LagSeconds: -1}
		if s, ok := info["master_last_io_seconds_ago"]; ok {
			link.LagSeconds, _ = strconv.ParseInt(s, 10, 64)
		}
		st.Links = append(st.Links, link)
		if link.Status != "up" {
			st.Findings = append(st.Findings, AppProductFinding{Key: ErrAppProductReplication, Severity: "WARN",
				Text: fmt.Sprintf("link to master %s:%s is %s", link.Host, link.Port, link.Status)})
		}
	default:
		st.Role = MonitorRoleStandalone
		var maxLag int64
		for i := 0; i < maxAppProductLinks; i++ {
			v, ok := info[fmt.Sprintf("slave%d", i)]
			if !ok {
				break
			}
			f := parseRedisFields(v)
			lag := masterOffset - infoInt(f, "offset")
			if lag < 0 {
				lag = 0
			}
			if lag > maxLag {
				maxLag = lag
			}
			l := AppProductLink{Role: "replica", Host: f["ip"], Port: f["port"], Status: f["state"], OffsetLag: lag, LagSeconds: -1}
			if s, ok := f["lag"]; ok {
				l.LagSeconds, _ = strconv.ParseInt(s, 10, 64)
			}
			st.Links = append(st.Links, l)
		}
		if len(st.Links) > 0 {
			st.Role = MonitorRolePrimary
			put("replication_offset_lag", strconv.FormatInt(maxLag, 10))
		}
	}

	// persistence: a failing save leaves the dataset unsaved
	if info["rdb_last_bgsave_status"] == "err" {
		st.Findings = append(st.Findings, AppProductFinding{Key: ErrAppProductPersistence, Severity: "ERROR",
			Text: fmt.Sprintf("the last background save (RDB) failed, %s changes not saved", info["rdb_changes_since_last_save"])})
	} else if info["aof_enabled"] == "1" && (info["aof_last_write_status"] == "err" || info["aof_last_bgrewrite_status"] == "err") {
		st.Findings = append(st.Findings, AppProductFinding{Key: ErrAppProductPersistence, Severity: "ERROR",
			Text: fmt.Sprintf("the append-only file is failing (write %s, rewrite %s)", info["aof_last_write_status"], info["aof_last_bgrewrite_status"])})
	}

	// memory
	if max == 0 {
		st.Findings = append(st.Findings, AppProductFinding{Key: ErrAppProductNoMaxMemory, Severity: "WARN",
			Text: fmt.Sprintf("no maxmemory set (%s used): the dataset can grow to the node's memory; set maxmemory below the app's memory", productHumanBytes(used))})
	} else if used*10 >= max*9 {
		policy := info["maxmemory_policy"]
		if d := productDelta(prev, "evicted_keys", evicted); d > 0 || policy == "noeviction" {
			what := fmt.Sprintf("%d keys evicted since the last check", d)
			if policy == "noeviction" {
				what = "policy noeviction: writes are refused once full"
			}
			st.Findings = append(st.Findings, AppProductFinding{Key: ErrAppProductMemory, Severity: "WARN",
				Text: fmt.Sprintf("memory %s of %s (%s%%), %s", productHumanBytes(used), productHumanBytes(max), productPct(used, max), what)})
		}
	}
	if d := productDelta(prev, "rejected_connections", rejected); d > 0 {
		st.Findings = append(st.Findings, AppProductFinding{Key: ErrAppProductConnections, Severity: "WARN",
			Text: fmt.Sprintf("%d connections rejected since the last check (maxclients reached)", d)})
	}
	return st
}
