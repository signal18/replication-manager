// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import "github.com/signal18/replication-manager/config"

// The clusters of a sharding (moved from prx_mariadbshardproxy.go when the sharding proxy moved
// to plugins/proxies/shardproxy): the cluster's view of its shards, read by the sharding proxy and
// the API, and the query runner the sharding proxy and the schema checks share.

func (cluster *Cluster) ShardProxyGetShardClusters() map[string]*Cluster {
	shardCluster := make(map[string]*Cluster)
	for _, cl := range cluster.clusterList {
		if cl.Conf.MdbsProxyOn && (cl.Conf.ClusterHead == cluster.Name || cl.Name == cluster.Name) {
			shardCluster[cl.Name] = cl
		}
	}
	return shardCluster
}

func (cluster *Cluster) ShardProxyGetHeadCluster() *Cluster {

	for _, cl := range cluster.clusterList {
		if cl.Conf.MdbsProxyOn && cl.Conf.ClusterHead == "" {
			return cl
		}
	}
	return nil
}

func (cluster *Cluster) RunQueryWithLog(server *ServerMonitor, query string) error {

	_, err := server.Conn.Exec(query)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlErr, "Sharding Proxy %s %s %s", server.URL, query, err)
		return err
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlInfo, "Sharding Proxy %s %s", server.URL, query)
	return nil
}
