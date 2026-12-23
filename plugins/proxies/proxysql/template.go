// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package proxysql

import (
	"fmt"
	"log"

	rmcluster "github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/opensvc"
)

func getProxysqlTemplate(cluster *rmcluster.Cluster, collector opensvc.Collector, servers string, agent opensvc.Host, prx *ProxySQLProxy) (string, error) {

	conf := `
[DEFAULT]
nodes = {env.nodes}
flex_primary = {env.nodes[0]}
topology = flex
rollback = false
orchestrate = start
`
	conf += "app = " + cluster.Conf.ProvCodeApp
	conf = conf + cluster.GetDockerDiskTemplate(collector)
	i := 0
	pod := fmt.Sprintf("%02d", i+1)
	conf = conf + cluster.GetPodDiskTemplate(collector, pod, agent.Node_name)
	conf = conf + prx.GetInitContainer(collector)
	//conf = conf + `post_provision = {svcmgr} -s {svcpath} push status;{svcmgr} -s {svcpath} compliance fix --attach --moduleset mariadb.svc.mrm.proxy
	//`
	conf = conf + cluster.GetPodNetTemplate(collector, pod, i)
	conf = conf + getPodDockerProxysqlTemplate(cluster, collector, pod)
	conf = conf + cluster.GetPodPackageTemplate(collector, pod)
	conf = conf + cluster.GetProxiesEnv(collector, servers, agent, prx)
	log.Println(conf)
	return conf, nil
}

func getPodDockerProxysqlTemplate(cluster *rmcluster.Cluster, collector opensvc.Collector, pod string) string {
	var vm string
	if collector.ProvProxMicroSrv == "docker" {
		vm = vm + `
[container#00` + pod + `]
type = docker
hostname = {svcname}.{namespace}.svc.{clustername}
image = ghcr.io/opensvc/pause
rm = true


[container#20` + pod + `]
tags = pod` + pod + `
type = docker
run_image = {env.proxysql_img}
rm = true
netns = container#00` + pod + `
run_args = --ulimit nofile=262144:262144
    -v /etc/localtime:/etc/localtime:ro
    -v {env.base_dir}/pod` + pod + `/etc/proxysql.cnf:/etc/proxysql.cnf:rw
		-v {env.base_dir}/pod` + pod + `/data:/var/lib/proxysql:rw
run_command = proxysql --initial -f -c /etc/proxysql.cnf
`
		if rmcluster.DockerMinusRm() {
			vm = vm + ` --rm
`
		}
	}
	return vm
}

// TemplateProvisioning: how the collector API provisions it (TemplatedProxy).
func (proxy *ProxySQLProxy) TemplateProvisioning() rmcluster.ProxyTemplateProvisioning {
	return rmcluster.ProxyTemplateProvisioning{ServiceName: proxy.ServiceName, ServerSeparator: ",", Placement: rmcluster.PlaceOnDatabaseAgents}
}

// ServiceTemplate is its collector-API service template (getProxysqlTemplate).
func (proxy *ProxySQLProxy) ServiceTemplate(collector opensvc.Collector, servers string, agent opensvc.Host) (string, error) {
	return getProxysqlTemplate(rmcluster.ClusterOf(proxy.ClusterGroup), collector, servers, agent, proxy)
}
