// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package haproxy

import (
	"os"
	"path/filepath"
	"testing"

	rmcluster "github.com/signal18/replication-manager/cluster"
)

// setupTestCluster and cleanupTestCluster are the cluster package's (cluster_chk_test.go), for
// the tests moved with HAProxy.
func setupTestCluster(t *testing.T, numServers int) *rmcluster.Cluster {
	cluster := &rmcluster.Cluster{
		Servers: make([]*rmcluster.ServerMonitor, numServers),
	}

	for i := 0; i < numServers; i++ {
		tempDir := t.TempDir()
		systemDir := filepath.Join(tempDir, ".system")
		err := os.MkdirAll(systemDir, 0755)
		if err != nil {
			t.Fatalf("Failed to create system directory for server %d: %v", i, err)
		}

		cluster.Servers[i] = &rmcluster.ServerMonitor{
			Datadir: tempDir,
			Host:    "127.0.0.1",
			Port:    string(rune(3306 + i)),
			SSTPort: string(rune(4493 + i)),
		}
	}

	return cluster
}

func cleanupTestCluster(t *testing.T, cluster *rmcluster.Cluster) {
	t.Logf("Cleaned up cluster with %d servers", len(cluster.Servers))
}
