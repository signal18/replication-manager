// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/opensvc"
)

const defaultOpenSVCPoolInfoCacheTTL = 5 * time.Minute

func (cluster *Cluster) GetGottyServer(srv string, rid string, agent string) (string, string, string) {
	return cluster.openSVCBackend().Terminal(srv, rid, agent)
}

func (cluster *Cluster) OpenSVCGetNodes() ([]Agent, error) {
	agents, err := cluster.openSVCBackend().Nodes()
	// the agent answered (an empty list included): the nodes can be initialised
	cluster.CanInitNodes = err == nil || errors.Is(err, errOpenSVCNoNodes)
	return agents, err
}

func (cluster *Cluster) OpenSVCGetPoolList() ([]string, error) {
	pools, err := cluster.OpenSVCGetPoolInfoList()
	if err != nil {
		return nil, err
	}

	names := make([]string, 0, len(pools))
	for _, pool := range pools {
		if pool.Name == "" {
			continue
		}
		names = append(names, pool.Name)
	}

	return names, nil
}

func (cluster *Cluster) OpenSVCGetPoolInfoList() ([]opensvc.PoolInfo, error) {
	return cluster.openSVCGetPoolInfoList(defaultOpenSVCPoolInfoCacheTTL, false)
}

func (cluster *Cluster) OpenSVCGetPoolInfoListFresh() ([]opensvc.PoolInfo, error) {
	return cluster.openSVCGetPoolInfoList(defaultOpenSVCPoolInfoCacheTTL, true)
}

func cloneOpenSVCPoolInfoList(pools []opensvc.PoolInfo) []opensvc.PoolInfo {
	if len(pools) == 0 {
		return nil
	}

	cloned := make([]opensvc.PoolInfo, len(pools))
	for i, p := range pools {
		caps := make([]string, len(p.Capabilities))
		copy(caps, p.Capabilities)
		p.Capabilities = caps
		cloned[i] = p
	}
	return cloned
}

func (cluster *Cluster) openSVCGetPoolInfoList(ttl time.Duration, forceRefresh bool) ([]opensvc.PoolInfo, error) {
	if !forceRefresh && ttl > 0 {
		cluster.opensvcPoolInfoCacheMu.RLock()
		cacheFresh := !cluster.opensvcPoolInfoCacheAt.IsZero() && time.Since(cluster.opensvcPoolInfoCacheAt) < ttl
		if cacheFresh {
			cached := cloneOpenSVCPoolInfoList(cluster.opensvcPoolInfoCache)
			cluster.opensvcPoolInfoCacheMu.RUnlock()
			return cached, nil
		}
		cluster.opensvcPoolInfoCacheMu.RUnlock()
	}

	// Multiple goroutines may reach here concurrently after the read-lock window.
	// The last writer wins; results are deterministic, so this is benign for a long TTL.
	svc := cluster.OpenSVCConnect()
	pools, err := svc.GetPoolInfoList()
	if err != nil {
		return nil, err
	}

	cluster.opensvcPoolInfoCacheMu.Lock()
	cluster.opensvcPoolInfoCache = cloneOpenSVCPoolInfoList(pools)
	cluster.opensvcPoolInfoCacheAt = time.Now()
	cluster.opensvcPoolInfoCacheMu.Unlock()

	return cloneOpenSVCPoolInfoList(pools), nil
}

// OpenSVCCreateMaps creates the cluster's namespace on the agent (the backend's CreateNamespace):
// its env secret, the password seeds through the store writer, the sensor's API key, its env
// config with the monitor's login and URL and the cluster's name.
func (cluster *Cluster) OpenSVCCreateMaps(agent string) error {
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		return errors.New("No support of Maps in Collector API")
	}
	b := cluster.openSVCBackend()
	return b.CreateNamespace(cluster.openSVCNamespace(agent), func() map[string]error {
		// the password seeds go through the store writer, the single writer of these keys
		// (#2356): a direct write first left the queue nothing to save, so a reprovision lost
		// <KEY>_OLD
		return cluster.seedOrchestratorPasswords(b.Svc)
	})
}

// OpenSVCSeviceStatus 0 not provision , 1 prov and up ,2 on error error
func (cluster *Cluster) GetOpenSVCSeviceStatus() (int, error) {

	svc := cluster.OpenSVCConnect()
	srvStatus, err := svc.GetServiceStatus(cluster.GetName())
	if err != nil {
		return 0, err
	}
	return srvStatus, nil
}

func (cluster *Cluster) OpenSVCUnprovisionSecret() {
	if err := cluster.openSVCBackend().RemoveNamespace(cluster.openSVCNamespace("")); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not unprovision the cluster's secret and config:  %s ", err)
	}
}

func (cluster *Cluster) ReloadOpenSVCDaemonNodeStats() error {
	if cluster.GetOrchestrator() == config.ConstOrchestratorOpenSVC {
		svc := cluster.OpenSVCConnect()
		stats, err := svc.GetDaemonNodeStats()
		if err != nil {
			return err
		}

		cluster.OpenSVCStats.Swap(stats)
	}
	return nil
}
