// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"github.com/signal18/replication-manager/cluster/configurator"
	"strings"

	"github.com/signal18/replication-manager/config"
)

// SplitPathAtCreation gives a cluster being created on OpenSVC with the ZFS storage template
// (prov-db-disk-fs zfs) the split path layout, the optimized one: its binary logs, InnoDB system
// files, redo and tmpdir on datasets of their own under .system (tmpdir never the container's small
// tmpfs). The nosplitpath db tag it may inherit (a cluster.d default section) is dropped, with an
// INFO event saying why. Called at the creation only (the API's cluster add, the gRPC add): an
// existing cluster's layout is never changed (its files are where its tags put them). true when
// the tag was dropped.
func (cluster *Cluster) SplitPathAtCreation() bool {
	// the orchestrator that makes the filesystem from prov-db-disk-fs (OpenSVC's storage template)
	if !cluster.Orchestrator().Traits().MakesDiskFS || !strings.EqualFold(strings.TrimSpace(cluster.Conf.ProvDiskFS), "zfs") {
		return false
	}
	if !cluster.Configurator.HaveTag(configurator.TypeDB, "nosplitpath") {
		return false
	}
	// the tag list only (DropDBTagConfig's credentials step belongs to a running cluster's change)
	cluster.Configurator.DropTag(configurator.TypeDB, "nosplitpath")
	cluster.Conf.ProvTags = strings.Join(cluster.Configurator.Tags(configurator.TypeDB), ",")
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"Cluster %s created on %s with the ZFS storage template: db tag nosplitpath dropped (inherited from the default tags), the database gets the split path layout (binlogs, InnoDB, redo and tmpdir on datasets of their own under .system)", cluster.Name, cluster.Orchestrator().Type())
	return true
}
