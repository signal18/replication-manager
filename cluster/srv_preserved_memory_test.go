// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"github.com/signal18/replication-manager/cluster/configurator"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

func TestMysqlSizeMB(t *testing.T) {
	for in, want := range map[string]int64{"8192M": 8192, "8g": 8192, "2048m": 2048, "8589934592": 8192, "1T": 1048576, "512K": 0} {
		if got, ok := mysqlSizeMB(in); !ok || got != want {
			t.Errorf("mysqlSizeMB(%q) = %d %v, want %d", in, got, ok, want)
		}
	}
	if _, ok := mysqlSizeMB("abc"); ok {
		t.Error("abc must not parse")
	}
}

// The 2026-11-17 master: 8 GB container, preserved buffer pool 8192M plus 2 GB key and
// aria buffers: WARN0322 opens on that server. The same server with no preserve (the
// configurator's own values fit) or a preserve that fits opens nothing.
func TestPreservedGlobalBuffersOverMemory(t *testing.T) {
	newServer := func(preserve map[string]string) (*Cluster, *ServerMonitor) {
		cl := &Cluster{Conf: &config.Config{ProvMem: "8192"}, ConfigStateMachine: &state.StateMachine{}}
		cl.ConfigStateMachine.Init()
		s := &ServerMonitor{URL: "db1:3306", ClusterGroup: cl, VariablesMap: config.NewVariablesMap()}
		for name, cfg := range map[string]string{"innodb_buffer_pool_size": "3934M", "key_buffer_size": "256M", "aria_pagecache_buffer_size": "256M", "query_cache_size": "0"} {
			v := config.NewVariableState(name)
			v.SetConfigValue(cfg)
			if p, ok := preserve[name]; ok {
				v.SetPreservedValue(p)
				v.PreservedSource = "server-specific"
			}
			s.VariablesMap.Store(name, v)
		}
		return cl, s
	}
	cl, s := newServer(map[string]string{"innodb_buffer_pool_size": "8192M", "key_buffer_size": "2048M", "aria_pagecache_buffer_size": "2048M"})
	if total, preserved, over := s.preservedGlobalBuffersOverMemory(); !over || total != 12288 || len(preserved) != 3 {
		t.Fatalf("db1 of 2026-11-17: total %d preserved %v over %v, want 12288, 3 preserved, over", total, preserved, over)
	}
	s.checkPreservedMemoryFitsContainer()
	if !cl.ConfigStateMachine.CurState.Search("WARN0322@db1:3306") {
		t.Fatal("WARN0322 must open")
	}
	for name, p := range map[string]map[string]string{"no preserve": {}, "preserve that fits": {"innodb_buffer_pool_size": "4096M"}} {
		cl, s := newServer(p)
		s.checkPreservedMemoryFitsContainer()
		if cl.ConfigStateMachine.CurState.Search("WARN0322@db1:3306") {
			t.Errorf("%s: WARN0322 must not open", name)
		}
	}
}

// The 07/12 analytic child: 16 GB container, preserved InnoDB 10 GB + Aria 4 GB + S3 128 MB, 16
// pack writers of 256 MB sort buffers: 18 GB, WARN0322 opens (it was OOM-killed). With
// replication-plugin-pack-threads 4 and InnoDB 8 GB it fits (13.1 GB). A cluster that is no
// analytic child counts no writer.
func TestPackWritersInMemoryCheck(t *testing.T) {
	newServer := func(bp string, threads, pack int, child bool) (*Cluster, *ServerMonitor) {
		cl := &Cluster{Conf: &config.Config{ProvMem: "16384", ReplicationPluginThreads: threads, ReplicationPluginPackThreads: pack}, ConfigStateMachine: &state.StateMachine{}}
		if child {
			cl.Conf.ReplicationPluginDestination = "repl-mariadb-s3-cdc"
		}
		cl.ConfigStateMachine.Init()
		s := &ServerMonitor{URL: "db1:3306", ClusterGroup: cl, VariablesMap: config.NewVariablesMap()}
		for name, p := range map[string]string{"innodb_buffer_pool_size": bp, "aria_pagecache_buffer_size": "4096M", "s3_pagecache_buffer_size": "128M"} {
			v := config.NewVariableState(name)
			v.SetConfigValue("512M")
			v.SetPreservedValue(p)
			v.PreservedSource = "cluster-level"
			s.VariablesMap.Store(name, v)
		}
		return cl, s
	}
	_, s := newServer("10240M", 16, 0, true)
	if total, _, over := s.preservedGlobalBuffersOverMemory(); !over || total != 10240+4096+128+16*256 {
		t.Fatalf("16 writers: total %d over %v", total, over)
	}
	_, s = newServer("8192M", 16, 4, true)
	if total, _, over := s.preservedGlobalBuffersOverMemory(); over || total != 8192+4096+128+4*256 {
		t.Fatalf("4 writers: total %d over %v", total, over)
	}
	// 16 writers with aria_sort_buffer_size 64M (the build profile): 8 GB + 4 GB + 128 MB + 1 GB fits
	_, s = newServer("8192M", 16, 0, true)
	sb := config.NewVariableState("aria_sort_buffer_size")
	sb.SetConfigValue("268434432")
	sb.SetPreservedValue("67108864")
	sb.PreservedSource = "cluster-level"
	s.VariablesMap.Store("aria_sort_buffer_size", sb)
	if total, _, over := s.preservedGlobalBuffersOverMemory(); over || total != 8192+4096+128+16*64 {
		t.Fatalf("16 writers of 64 MB: total %d over %v", total, over)
	}
	_, s = newServer("10240M", 16, 0, false)
	if total, _, _ := s.preservedGlobalBuffersOverMemory(); total != 10240+4096+128 {
		t.Fatalf("no analytic child: total %d", total)
	}
}

// A 16 GB ColumnStore server: block cache 10 GB + join memory 4 GB set in MB, InnoDB 512 MB and
// Aria 4 GB from the configurator: 18.5 GB, WARN0322 opens with nothing preserved. Join memory 2 GB
// and Aria 1 GB: 13.5 GB, it fits. The same sizes on a server without the mcs tag count nothing.
func TestColumnstoreMemoryInMemoryCheck(t *testing.T) {
	newServer := func(umMB int, aria string, tags []string) (*Cluster, *ServerMonitor) {
		cl := &Cluster{Conf: &config.Config{ProvMem: "16384"}, ConfigStateMachine: &state.StateMachine{}}
		cl.ConfigStateMachine.Init()
		cl.Configurator.ClusterConfig.ProvMem = "16G"
		cl.Configurator.ClusterConfig.ProvMemSharedPct = "threads:10,innodb:74,aria:25,columnstore:1"
		cl.Configurator.ClusterConfig.ProvDbColumnstoreBlockCacheMb = 10240
		cl.Configurator.ClusterConfig.ProvDbColumnstoreUmMemMb = umMB
		cl.Configurator.SetTags(configurator.TypeDB, tags)
		s := &ServerMonitor{URL: "db1:3306", ClusterGroup: cl, VariablesMap: config.NewVariablesMap()}
		for name, cfg := range map[string]string{"innodb_buffer_pool_size": "512M", "aria_pagecache_buffer_size": aria} {
			v := config.NewVariableState(name)
			v.SetConfigValue(cfg)
			s.VariablesMap.Store(name, v)
		}
		return cl, s
	}
	cl, s := newServer(4096, "4096M", []string{"mcs"})
	if total, _, over := s.preservedGlobalBuffersOverMemory(); !over || total != 18944 {
		t.Fatalf("total %d over %v, want 18944 over", total, over)
	}
	s.checkPreservedMemoryFitsContainer()
	if !cl.ConfigStateMachine.CurState.Search("WARN0322@db1:3306") {
		t.Fatal("WARN0322 must open")
	}
	for _, tc := range []struct {
		name  string
		umMB  int
		aria  string
		tags  []string
		total int64
	}{{"fitting sizes", 2048, "1024M", []string{"mcs"}, 13824}, {"no mcs tag", 4096, "4096M", []string{"innodb"}, 4608}} {
		_, s := newServer(tc.umMB, tc.aria, tc.tags)
		if total, _, over := s.preservedGlobalBuffersOverMemory(); over || total != tc.total {
			t.Errorf("%s: total %d over %v, want %d, not over", tc.name, total, over, tc.total)
		}
	}
}
