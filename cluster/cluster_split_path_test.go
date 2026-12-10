// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"github.com/signal18/replication-manager/cluster/configurator"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// A cluster created on OpenSVC with the ZFS storage template drops an inherited nosplitpath tag
// (the split path layout); on another storage, or another orchestrator, its tags are kept.
func TestSplitPathAtCreation(t *testing.T) {
	for _, c := range []struct {
		orch, fs string
		drop     bool
	}{
		{config.ConstOrchestratorOpenSVC, "zfs", true},
		{config.ConstOrchestratorOpenSVC, "ext4", false},
		{config.ConstOrchestratorKubernetes, "zfs", false},
	} {
		cl := newTestClusterForAddApp(t, "c1")
		cl.Conf.ProvOrchestrator, cl.Conf.ProvDiskFS = c.orch, c.fs
		cl.Configurator.SetTags(configurator.TypeDB, []string{"innodb", "nosplitpath", "spider"})
		cl.Conf.ProvTags = "innodb,nosplitpath,spider"
		if got := cl.SplitPathAtCreation(); got != c.drop {
			t.Fatalf("%s %s: dropped %v", c.orch, c.fs, got)
		}
		if cl.Configurator.HaveTag(configurator.TypeDB, "nosplitpath") == c.drop || !cl.Configurator.HaveTag(configurator.TypeDB, "spider") {
			t.Fatalf("%s %s: tags %v", c.orch, c.fs, cl.Configurator.Tags(configurator.TypeDB))
		}
	}
}
