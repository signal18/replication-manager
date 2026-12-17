// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Author: Guillaume Lefranc <guillaume@signal18.io>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package server

import (
	"fmt"
	"maps"
	"slices"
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
	repman.ImmuableFlagMaps[clusterName] = maps.Clone(repman.ImmuableFlagMaps["default"])
	repman.DynamicFlagMaps[clusterName] = maps.Clone(repman.DynamicFlagMaps["default"])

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

// platformSysOpsMinOthers is the number of other clusters an account must be extsysops of before a
// new cluster takes it: with one other cluster, "on every other cluster" says nothing, and a
// customer's external sysops sold for that cluster would follow onto every new one.
const platformSysOpsMinOthers = 2

// platformExtSysOps returns the accounts that hold the extsysops role on every other cluster of
// this Cloud18 instance (the platform's sysops on a partner instance), and the cluster to copy them
// from (the first other cluster in the cluster order). Nothing when the instance is not Cloud18,
// when it has fewer than platformSysOpsMinOthers other clusters, or when one other cluster lacks
// the account: an external sysops named on some clusters only is a per-cluster relationship, not
// the platform's. The instance's owner (the Cloud18 git user), an account that is also sysops and
// the instance's own accounts are never in the list.
// Doc: doc/implementation/cloud18/PLATFORM_SYSOPS_ON_NEW_CLUSTER.md
func (repman *ReplicationManager) platformExtSysOps(cl *cluster.Cluster) (*cluster.Cluster, []string) {
	if cl == nil || repman.Conf == nil || !repman.Conf.Cloud18 {
		return nil, nil
	}
	repman.Lock()
	var others []*cluster.Cluster
	for _, name := range repman.ClusterList {
		if name == cl.Name {
			continue
		}
		if o := repman.Clusters[name]; o != nil && o != cl {
			others = append(others, o)
		}
	}
	repman.Unlock()
	if len(others) < platformSysOpsMinOthers {
		return nil, nil
	}

	isPlatformExtSysOps := func(name string, u cluster.APIUser) bool {
		return name != "admin" && name != "system" && name != repman.Conf.Cloud18GitUser &&
			u.Roles[config.RoleExtSysOps] && !u.Roles[config.RoleSysOps]
	}
	var accounts []string
	for name, u := range others[0].GetAPIUsers() {
		if !isPlatformExtSysOps(name, u) {
			continue
		}
		onEvery := true
		for _, o := range others[1:] {
			if ou, ok := o.GetAPIUsers()[name]; !ok || !isPlatformExtSysOps(name, ou) {
				onEvery = false
				break
			}
		}
		if onEvery {
			accounts = append(accounts, name)
		}
	}
	slices.Sort(accounts)
	return others[0], accounts
}

// AddPlatformExtSysOps gives a new cluster of a Cloud18 instance the platform's sysops
// accounts (platformExtSysOps): each with the roles, grants and credential it has on the other
// clusters, so the platform sees the cluster from its creation, whatever path created it (the
// API and GUI add, self-service, staging, a git import). An account the cluster already has is
// left as it is. Each add is in the cluster's security log (user, delegator admin, grants). It
// returns the accounts added (the callers ignore it; the tests read it).
func (repman *ReplicationManager) AddPlatformExtSysOps(cl *cluster.Cluster) []string {
	from, accounts := repman.platformExtSysOps(cl)
	var added []string
	for _, name := range accounts {
		ok, err := cl.CopyAPIUser(from, name)
		if err != nil {
			cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Cluster %s: the platform account %s is not added: %s", cl.Name, name, err)
			continue
		}
		if ok {
			// the add itself is in the security log (addUser): user, delegator admin, grants
			added = append(added, name)
		}
	}
	if len(added) > 0 {
		cl.Save()
	}
	return added
}
