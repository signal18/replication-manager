// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package redis

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/plugins/monitors"
	mt "github.com/signal18/replication-manager/plugins/monitors/monitortest"
)

func findingKeys(st *monitors.Status) map[string]monitors.Finding {
	out := map[string]monitors.Finding{}
	for _, f := range st.Findings {
		out[f.Key] = f
	}
	return out
}

func TestRedisStatusMaster(t *testing.T) {
	st := statusFrom(parseRedisInfo(mt.RedisInfoMaster), nil)
	if st.Flavor != "valkey" || st.Version != "8.0.1" {
		t.Fatalf("flavor/version: %s %s", st.Flavor, st.Version)
	}
	if st.Role != monitors.RolePrimary || len(st.Links) != 1 || st.Links[0].OffsetLag != 100 || st.Links[0].LagSeconds != 1 {
		t.Fatalf("role and links: %s %+v", st.Role, st.Links)
	}
	if st.Values["hit_ratio"] != "90.0" || st.Values["keys"] != "7" || st.Values["ops_per_sec"] != "42" || st.Values["replication_offset_lag"] != "100" {
		t.Fatalf("values: %v", st.Values)
	}
	f := findingKeys(st)
	if _, ok := f[monitors.ErrNoMaxMemory]; !ok || len(f) != 1 {
		t.Fatalf("maxmemory 0 must open APPERR017 only: %+v", st.Findings)
	}
}

func TestRedisStatusReplicaDownAndPersistence(t *testing.T) {
	info := parseRedisInfo(`redis_version:7.2.4
role:slave
master_host:10.0.0.1
master_port:6379
master_link_status:down
used_memory:950
maxmemory:1000
maxmemory_policy:allkeys-lru
evicted_keys:10
rejected_connections:3
rdb_last_bgsave_status:err
rdb_changes_since_last_save:12
`)
	prev := &monitors.Status{Counters: map[string]int64{"evicted_keys": 4, "rejected_connections": 1}}
	st := statusFrom(info, prev)
	if st.Flavor != "redis" || st.Role != monitors.RoleReplica || len(st.Links) != 1 || st.Links[0].Status != "down" {
		t.Fatalf("replica: %+v", st)
	}
	f := findingKeys(st)
	for _, k := range []string{monitors.ErrReplication, monitors.ErrPersistence, monitors.ErrMemory, monitors.ErrConnections} {
		if _, ok := f[k]; !ok {
			t.Fatalf("missing %s in %+v", k, st.Findings)
		}
	}
	if f[monitors.ErrPersistence].Severity != "ERROR" || !strings.Contains(f[monitors.ErrMemory].Text, "6 keys evicted") {
		t.Fatalf("findings: %+v", st.Findings)
	}
	// no previous check: the counters give no delta, an LRU cache full is normal
	st = statusFrom(info, nil)
	if _, ok := findingKeys(st)[monitors.ErrMemory]; ok {
		t.Fatalf("first check must not open APPERR016 on an eviction policy")
	}
}

func TestRedisAOFFailing(t *testing.T) {
	st := statusFrom(parseRedisInfo("redis_version:7\nrole:master\nmaxmemory:10\nused_memory:1\naof_enabled:1\naof_last_write_status:err\naof_last_bgrewrite_status:ok\nrdb_last_bgsave_status:ok\n"), nil)
	if f := findingKeys(st); f[monitors.ErrPersistence].Severity != "ERROR" || st.Role != monitors.RoleStandalone {
		t.Fatalf("AOF write err must open APPERR014: %+v", st)
	}
}

func TestRedisCheckOverTheWire(t *testing.T) {
	info := strings.ReplaceAll(mt.RedisInfoMaster, "\n", "\r\n")
	host, port := mt.Redis(t, "s3cr3t-pass", info)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	st, err := monitors.Check(ctx, Monitor{}, monitors.Target{Host: host, Port: port, Password: "s3cr3t-pass"})
	if err != nil || st.Version != "8.0.1" {
		t.Fatalf("check: %v %+v", err, st)
	}
	_, err = monitors.Check(ctx, Monitor{}, monitors.Target{Host: host, Port: port, Password: "wrong-pass-value"})
	if err == nil || strings.Contains(err.Error(), "wrong-pass-value") || !strings.Contains(err.Error(), "authentication refused") {
		t.Fatalf("a wrong password: %v", err)
	}
	_, err = monitors.Check(ctx, Monitor{}, monitors.Target{Host: host, Port: port})
	if err == nil || !strings.Contains(err.Error(), "requires a password") {
		t.Fatalf("no password: %v", err)
	}
}
