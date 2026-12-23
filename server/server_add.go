// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Author: Guillaume Lefranc <guillaume@signal18.io>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package server

import (
	"fmt"
	"maps"
	"strings"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
)

func (repman *ReplicationManager) AddCluster(clusterName string, clusterHead string) error {
	var myconf = make(map[string]config.Config)
	myconf[clusterName] = *repman.Conf

	// Held across the whole register-then-start window (not just StartCluster)
	// so this can't interleave with FetchDynamicClustersFromGit or
	// PullCloud18Configs registering/starting the same cluster name at the
	// same time —
	repman.runtimeClusterStartMu.Lock()
	defer repman.runtimeClusterStartMu.Unlock()

	// The caller (e.g. handlerMuxClusterAdd) typically checked existence
	// before calling AddCluster, but that check happened before this lock was
	// acquired — a concurrent AddCluster/import/auto-discovery for the same
	// name could have registered it while this call was waiting. Re-check now
	// that the lock is actually held, so two racing callers can't both append
	// the same cluster name and double-start it.
	if repman.hasLocalCluster(clusterName) {
		return fmt.Errorf("cluster %s already exists", clusterName)
	}
	if strings.EqualFold(clusterName, config.OrchestratorConfigTable) {
		// the [orchestrator] table holds the orchestrator blocks (ORCHESTRATOR_INTERFACE.md 3.1)
		return fmt.Errorf("cluster name %s is reserved", clusterName)
	}

	repman.Lock()
	repman.ClusterList = append(repman.ClusterList, clusterName)
	repman.Confs[clusterName] = *repman.Conf

	repman.VersionConfs[clusterName] = new(config.ConfVersion)
	repman.VersionConfs[clusterName].ConfInit = *repman.Conf

	// copies, never the default section's maps themselves: a setting changed on this cluster
	// is written into its dynamic map, and with the default's map shared every cluster added
	// through the API took it too, saved in its own TOML and loaded at the next start (dev3
	// 2026-12-10: a MySQL 8.4 cluster came back as the Galera cluster added before it)
	// the instance-default keys ([Default] prov-orchestrator) are the new cluster's starting
	// value, not a pin: its own choice is saved and kept (#2657)
	repman.ImmuableFlagMaps[clusterName] = config.ClusterImmutableFromDefault(repman.ImmuableFlagMaps["default"])
	repman.DynamicFlagMaps[clusterName] = maps.Clone(repman.DynamicFlagMaps["default"])
	// the instance's values of the type-scoped keys: kept while the new cluster is of the
	// instance's type, dropped when it starts on, or later chooses, another type (#2681)
	newConf := repman.Confs[clusterName]
	newConf.ScopeInstanceOrchestratorKeysAtLoad(repman.Conf.InstanceOrchestratorType(),
		repman.Conf.OrchestratorTypeOf(repman.Conf.ConfiguredOrchestrator()),
		repman.ImmuableFlagMaps[clusterName], repman.DynamicFlagMaps[clusterName], nil)
	repman.Confs[clusterName] = newConf

	repman.Unlock()

	cluster, _ := repman.StartCluster(clusterName)

	repman.refreshAllPeers()
	//fmt.Printf("ADD CLUSTER def map :\n")
	//fmt.Printf("%s\n", repman.ImmuableFlagMaps)
	//cluster.Conf.PrintConf()

	//cluster.SetClusterHead(clusterHead)
	//cluster.SetClusterHead(clusterName)
	//cluster.SetClusterList(repman.Clusters)
	cluster.ConfigManager.SaveConfig(cluster, true)
	return nil

}

func (repman *ReplicationManager) CreateAdminUserForm(username string) cluster.UserForm {
	return cluster.UserForm{
		Username: username,
		Roles:    "sysops dbops",
		Grants:   "cluster db proxy prov global grant show sale extrole app terminal token alert",
	}
}

func (repman *ReplicationManager) CreateExtSysopsForm(username string) cluster.UserForm {
	return cluster.UserForm{
		Username: username,
		Roles:    config.RoleExtSysOps,
		Grants:   config.GetDefaultGrants(config.RoleExtSysOps),
	}
}

func (repman *ReplicationManager) CreateExtDBOpsForm(username string) cluster.UserForm {
	return cluster.UserForm{
		Username: username,
		Roles:    config.RoleExtDBOps,
		Grants:   config.GetDefaultGrants(config.RoleExtDBOps),
	}
}

func (repman *ReplicationManager) CreateDBOpsForm(username string) cluster.UserForm {
	return cluster.UserForm{
		Username: username,
		Roles:    config.RoleDBOps,
		Grants:   config.GetDefaultGrants(config.RoleDBOps),
	}
}

func (repman *ReplicationManager) CreateSponsorForm(username string) cluster.UserForm {
	return cluster.UserForm{
		Username: username,
		Roles:    config.RoleSponsor,
		Grants:   config.GetDefaultGrants(config.RoleSponsor),
	}
}

func (repman *ReplicationManager) AddCloud18GitUser(cl *cluster.Cluster, reloadACL bool) error {
	username := repman.Conf.Cloud18GitUser

	// Create user and grant for new cluster
	userform := repman.CreateAdminUserForm(username)

	if _, ok := cl.GetAPIUsers()[username]; ok {
		return cl.UpdateUser(userform, "admin", reloadACL)
	} else {
		return cl.AddUser(userform, "admin", reloadACL)
	}
}

func (repman *ReplicationManager) AddLocalAdminUserACL(cl *cluster.Cluster, reloadACL bool) error {
	username := "admin"
	// Create user and grant for new cluster
	userform := repman.CreateAdminUserForm(username)

	if _, ok := cl.GetAPIUsers()[username]; ok {
		return cl.UpdateUser(userform, "admin", reloadACL)
	}

	return fmt.Errorf("User %s not found in cluster %s", username, cl.Name)
}
