// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// globalBufferVariables are the global memory buffers a server allocates once, whatever
// its connection count: their sum must fit the container memory.
var globalBufferVariables = []string{"innodb_buffer_pool_size", "key_buffer_size", "aria_pagecache_buffer_size", "s3_pagecache_buffer_size", "query_cache_size"}

// ariaSortBufferDefaultMB: aria_sort_buffer_size when the server's config does not set it (256 MB)
const ariaSortBufferDefaultMB = 256

// packWritersMB is the memory the pack of a CDC version takes on an analytic child beside the
// global buffers: each pack writer fills an empty Aria table, whose keys are rebuilt at the end
// with a sort buffer of its own (aria_sort_buffer_size), replication-plugin-pack-threads of them at
// once (0: replication-plugin-threads). 16 writers on 14 GB of caches OOM-killed a 16 GB test
// child (07/12). 0 on a cluster that is no analytic child.
func (server *ServerMonitor) packWritersMB() (int64, int) {
	cluster := server.ClusterGroup
	if !cluster.HasAnalyticChild() {
		return 0, 0
	}
	writers := cluster.Conf.ReplicationPluginPackThreads
	if writers <= 0 {
		writers = cluster.Conf.ReplicationPluginThreads
	}
	if writers <= 0 {
		return 0, 0
	}
	sortMB := int64(ariaSortBufferDefaultMB)
	if v, ok := server.VariablesMap.CheckAndGet("aria_sort_buffer_size"); ok {
		val := ""
		switch {
		case v.Preserved != nil:
			val = v.Preserved.String()
		case v.Config != nil:
			val = v.Config.String()
		case v.Runtime != nil:
			val = v.Runtime.String()
		}
		if mb, ok := mysqlSizeMB(val); ok && mb > 0 {
			sortMB = mb
		}
	}
	return int64(writers) * sortMB, writers
}

// mysqlSizeMB reads a MySQL size value in MB: a plain number is bytes, K/M/G/T suffixes
// are powers of 1024 (my.cnf units).
func mysqlSizeMB(v string) (int64, bool) {
	v = strings.ToUpper(strings.TrimSpace(v))
	mult := 1.0 / (1024 * 1024)
	switch {
	case strings.HasSuffix(v, "K"):
		mult, v = 1.0/1024, strings.TrimSuffix(v, "K")
	case strings.HasSuffix(v, "M"):
		mult, v = 1, strings.TrimSuffix(v, "M")
	case strings.HasSuffix(v, "G"):
		mult, v = 1024, strings.TrimSuffix(v, "G")
	case strings.HasSuffix(v, "T"):
		mult, v = 1024*1024, strings.TrimSuffix(v, "T")
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f < 0 {
		return 0, false
	}
	return int64(f * mult), true
}

// preservedGlobalBuffersOverMemory sums the global buffers the server will start with
// (the preserved value where one is kept, the configurator value otherwise) and reports
// the sum and the preserved part when at least one is preserved and the sum reaches the
// container memory (prov-db-memory). A preserve kept from a larger container (e.g. an
// 8 GB buffer pool in an 8 GB container after a resize down) is how a full read
// OOM-killed a master (dbaas-portal, 2026-11-17).
func (server *ServerMonitor) preservedGlobalBuffersOverMemory() (totalMB int64, preserved []string, over bool) {
	cluster := server.ClusterGroup
	memMB, ok := mysqlSizeMB(cluster.Conf.ProvMem + "M")
	if !ok || memMB <= 0 || server.VariablesMap == nil {
		return 0, nil, false
	}
	for _, name := range globalBufferVariables {
		v, ok := server.VariablesMap.CheckAndGet(name)
		if !ok {
			continue
		}
		val := ""
		if v.IsPreserved() {
			val = v.Preserved.String()
			preserved = append(preserved, name+"="+val)
		} else if v.Config != nil {
			val = v.Config.String()
		}
		if mb, ok := mysqlSizeMB(val); ok {
			totalMB += mb
		}
	}
	// the pack writers of an analytic child count beside the buffers
	if mb, writers := server.packWritersMB(); mb > 0 {
		totalMB += mb
		if len(preserved) > 0 {
			preserved = append(preserved, fmt.Sprintf("%d pack writers x aria_sort_buffer_size = %d MB", writers, mb))
		}
	}
	// ColumnStore's block cache and join memory live outside every MariaDB buffer: counted on a
	// server that loads it, and its absolute sizes (prov-db-columnstore-*-mb) are explicit
	// values as a preserve is, so they can open the warning
	if cacheMB, umMB, explicit := cluster.Configurator.ColumnstoreMemoryMB(); cacheMB+umMB > 0 {
		totalMB += cacheMB + umMB
		if explicit || len(preserved) > 0 {
			preserved = append(preserved, fmt.Sprintf("ColumnStore block cache %d MB + join memory %d MB (prov-db-columnstore-block-cache-mb, prov-db-columnstore-um-mem-mb)", cacheMB, umMB))
		}
	}
	return totalMB, preserved, len(preserved) > 0 && totalMB >= memMB
}

// checkPreservedMemoryFitsContainer opens WARN0322 (config domain, this server) while the
// global buffers of its preserved config reach the container memory.
func (server *ServerMonitor) checkPreservedMemoryFitsContainer() {
	cluster := server.ClusterGroup
	total, preserved, over := server.preservedGlobalBuffersOverMemory()
	if !over {
		return
	}
	memMB, _ := mysqlSizeMB(cluster.Conf.ProvMem + "M")
	cluster.ConfigStateMachine.AddState("WARN0322", state.State{ErrType: config.LvlWarn, ErrKey: "WARN0322", ServerUrl: server.URL, ErrFrom: "CONF",
		ErrDesc: fmt.Sprintf(clusterError["WARN0322"], server.URL, total, strings.Join(preserved, ", "), memMB)})
}
