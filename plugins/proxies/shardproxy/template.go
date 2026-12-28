// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package shardproxy

import (
	"fmt"
	"log"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/plugins/proxies"
)

func GetShardproxyTemplate(cluster proxies.ShardingCluster, collector opensvc.Collector, servers string, agent opensvc.Host, prx *MariadbShardProxy) (string, error) {

	ipPods := ""

	conf := `
[DEFAULT]
nodes = {env.nodes}
flex_primary = {env.nodes[0]}
topology = flex
rollback = false
orchestrate = start
`
	conf += "app = " + cluster.GetConf().ProvCodeApp
	conf = conf + cluster.GetDockerDiskTemplate(collector)
	i := 0
	pod := fmt.Sprintf("%02d", i+1)
	conf = conf + cluster.GetPodDiskTemplate(collector, pod, agent.Node_name)
	conf = conf + `# post_provision = {svcmgr} -s  {svcpath} push status;{svcmgr} -s  {svcpath} compliance fix --attach --moduleset mariadb.svc.mrm.db
`
	conf = conf + cluster.GetPodNetTemplate(collector, pod, i)
	conf = conf + prx.GetInitContainer(collector)
	conf = conf + GetPodDockerShardproxyTemplate(cluster, collector, pod)
	conf = conf + cluster.GetPodPackageTemplate(collector, pod)
	ipPods = ipPods + `ip_pod` + fmt.Sprintf("%02d", i+1) + ` = ` + prx.Host + `
`
	ips := strings.Split(collector.ProvProxNetGateway, ".")
	masks := strings.Split(collector.ProvProxNetMask, ".")
	for i, mask := range masks {
		if mask == "0" {
			ips[i] = "0"
		}
	}
	network := strings.Join(ips, ".")
	conf = conf + `
[env]
nodes = ` + agent.Node_name + `
size = ` + collector.ProvProxDisk + `g
` + ipPods + `
port_pod` + fmt.Sprintf("%02d", i+1) + ` = ` + strconv.Itoa(prx.WritePort) + `
mysql_root_password = ` + prx.Pass + `
mysql_root_user = ` + prx.User + `
network = ` + network + `
gateway =  ` + collector.ProvProxNetGateway + `
netmask =  ` + collector.ProvProxNetMask + `
maxscale_img = ` + collector.ProvProxDockerMaxscaleImg + `
haproxy_img = ` + collector.ProvProxDockerHaproxyImg + `
proxysql_img = ` + collector.ProvProxDockerProxysqlImg + `
shardproxy_img = ` + collector.ProvProxDockerShardproxyImg + `
base_dir = /srv/{namespace}-{svcname}
max_iops = ` + collector.ProvIops + `
max_mem = ` + collector.ProvMem + `
max_cores = ` + collector.ProvCores + `
micro_srv = ` + collector.ProvMicroSrv + `
gcomm	 = ` + cluster.GetClusterGComm() + `
mrm_api_addr = ` + cluster.GetConf().MonitorAddress + ":" + cluster.GetConf().HttpPort + `
mrm_cluster_name = ` + cluster.GetClusterName() + `
server_id = ` + string(prx.Id[2:10]) + `

`
	log.Println(conf)
	return conf, nil
}

func GetPodDockerShardproxyTemplate(cluster proxies.Cluster, collector opensvc.Collector, pod string) string {
	var vm string
	if collector.ProvMicroSrv == "docker" {
		vm = vm + `
[container#00` + pod + `]
type = docker
hostname = {svcname}.{namespace}.svc.{clustername}
image = ghcr.io/opensvc/pause
rm = true


[container#20` + pod + `]
tags = pod` + pod + `
type = docker
run_image = {env.shardproxy_img}
rm =true
netns = container#00` + pod + `
run_args = -e SHARDPROXY_ROOT_PASSWORD={env.mysql_root_password}
 -e MYSQL_ROOT_PASSWORD={env.mysql_root_password}
 -e MYSQL_INITDB_SKIP_TZINFO=yes
 -v /etc/localtime:/etc/localtime:ro
 -v {env.base_dir}/pod` + pod + `/data:/var/lib/mysql:rw
 -v {env.base_dir}/pod` + pod + `/etc/mysql:/etc/mysql:rw
 -v {env.base_dir}/pod` + pod + `/init:/docker-entrypoint-initdb.d:rw
`

		if cluster.GetDockerMinusRm() {
			vm = vm + ` --rm
`
		}
	}
	return vm
}

// TemplateProvisioning: how the collector API provisions it (TemplatedProxy).
func (proxy *MariadbShardProxy) TemplateProvisioning() proxies.ProxyTemplateProvisioning {
	return proxies.ProxyTemplateProvisioning{ServiceName: proxy.ServiceName, ServerSeparator: " ", PlacementGatesDefinition: true}
}

// ServiceTemplate is its collector-API service template (GetShardproxyTemplate).
func (proxy *MariadbShardProxy) ServiceTemplate(collector opensvc.Collector, servers string, agent opensvc.Host) (string, error) {
	return GetShardproxyTemplate(proxy.shardingCluster(), collector, servers, agent, proxy)
}

// AlreadyServing: a sharding proxy can be declared in several clusters; one that already answers
// is not provisioned again (SelfServingProxy).
func (proxy *MariadbShardProxy) AlreadyServing() bool {
	cluster := proxy.ClusterGroup
	// Source name will equal to cluster name
	srv, _ := cluster.NewProxyDatabaseServer(proxy.GetHost()+":"+proxy.GetPort(), proxy.User, proxy.Pass, proxy.shardingCluster().GetDomain())
	err := srv.Refresh()
	if err == nil {
		cluster.LogModulePrintf(cluster.GetConf().Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "Can connect to requested signal18 sharding proxy")
		//that's ok a sharding proxy can be decalre in multiple cluster , should not block provisionning
		return true
	}
	// the monitor is the cluster's already (NewProxyDatabaseServer)
	return false
}
