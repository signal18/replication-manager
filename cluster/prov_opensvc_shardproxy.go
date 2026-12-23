// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

func (cluster *Cluster) OpenSVCGetShardProxyVolumeSecret() map[string]string {
	svcvol := make(map[string]string)
	svcvol["name"] = "{name}-sec"
	svcvol["type"] = "shm"
	svcvol["size"] = "1m"
	svcvol["secrets"] = "env/SHARDPROXY_ROOT_PASSWORD:/"
	svcvol["user"] = "99"
	svcvol["perm"] = "600"
	svcvol["dirperm"] = "700"
	return svcvol
}
