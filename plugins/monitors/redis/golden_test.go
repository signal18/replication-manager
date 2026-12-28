// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package redis

import (
	"strings"
	"testing"

	"github.com/signal18/replication-manager/plugins/monitors"
	mt "github.com/signal18/replication-manager/plugins/monitors/monitortest"
)

func statusFrom(info map[string]string, prev *monitors.Status) *monitors.Status {
	return mt.WithChecks(Monitor{}, redisStatusFromInfo(info), prev)
}

// TestStatusGolden: what the check returns, per scenario (the golden recorded on develop before the move, #2702).
func TestStatusGolden(t *testing.T) {
	out := map[string]*monitors.Status{}
	// a master with a replica, a replica down with persistence failing (with and without a
	// previous check), the AOF failing, a Valkey loading, and a whole check over RESP
	out["master"] = statusFrom(parseRedisInfo(mt.RedisInfoMaster), nil)
	replica := parseRedisInfo("redis_version:7.2.4\nrole:slave\nmaster_host:10.0.0.1\nmaster_port:6379\nmaster_link_status:down\nused_memory:950\nmaxmemory:1000\nmaxmemory_policy:allkeys-lru\nevicted_keys:10\nrejected_connections:3\nrdb_last_bgsave_status:err\nrdb_changes_since_last_save:12\n")
	out["replica_down_prev"] = statusFrom(replica, &monitors.Status{Counters: map[string]int64{"evicted_keys": 4, "rejected_connections": 1}})
	out["replica_down_first"] = statusFrom(replica, nil)
	out["aof_failing"] = statusFrom(parseRedisInfo("redis_version:7\nrole:master\nmaxmemory:10\nused_memory:1\naof_enabled:1\naof_last_write_status:err\naof_last_bgrewrite_status:ok\nrdb_last_bgsave_status:ok\n"), nil)
	out["valkey_loading"] = statusFrom(map[string]string{"valkey_version": "8.1.12", "role": "master", "loading": "1", "loading_loaded_perc": "42.0", "maxmemory": "1000"}, nil)
	rHost, rPort := mt.Redis(t, "s3cr3t-pass", strings.ReplaceAll(mt.RedisInfoMaster, "\n", "\r\n"))
	out["check"] = mt.Check(t, Monitor{}, monitors.Target{Host: rHost, Port: rPort, Password: "s3cr3t-pass"})
	out["graphs_full"] = statusFrom(map[string]string{"redis_version": "8.0", "used_memory": "10", "maxmemory": "100", "instantaneous_ops_per_sec": "3",
		"keyspace_hits": "5", "keyspace_misses": "1", "evicted_keys": "0", "expired_keys": "0", "connected_clients": "1", "blocked_clients": "0",
		"role": "master", "connected_slaves": "1", "master_repl_offset": "100", "slave0": "ip=10.0.0.2,port=6379,state=online,offset=90,lag=0", "db0": "keys=4,expires=0"}, nil)
	mt.CompareStatuses(t, out)
}
