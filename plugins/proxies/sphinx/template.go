// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package sphinx

import (
	"fmt"
	"log"

	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/plugins/proxies"
)

func getSphinxTemplate(cluster proxies.Cluster, collector opensvc.Collector, servers string, agent opensvc.Host, prx *SphinxProxy) (string, error) {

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
	conf = conf + prx.GetInitContainer(collector)
	//	conf = conf + `post_provision = {svcmgr} -s {svcpath} push status;{svcmgr} -s {svcpath} compliance fix --attach --moduleset mariadb.svc.mrm.proxy
	//`
	conf = conf + cluster.GetPodNetTemplate(collector, pod, i)
	conf = conf + getPodDockerSphinxTemplate(cluster, collector, pod)
	conf = conf + cluster.GetPodPackageTemplate(collector, pod)
	conf = conf + `[task0]
schedule = ` + cluster.GetConf().ProvSphinxCron + `
command = {env.base_dir}/{namespace}-{svcname}/pod01/init/reindex.sh
user = root
run_requires = fs#01(up,stdby up)

`
	conf = conf + cluster.GetProxiesEnv(collector, servers, agent, prx)

	log.Println(conf)
	return conf, nil
}

func getPodDockerSphinxTemplate(cluster proxies.Cluster, collector opensvc.Collector, pod string) string {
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
run_image = {env.sphinx_img}
netns = container#00` + pod + `
rm = true
run_args = --ulimit nofile=262144:262144 ` + sphinxLayoutOf(cluster.GetConf().ProvSphinxImg).runArgs("{env.base_dir}/pod"+pod) + `
run_command = ` + sphinxLayoutOf(cluster.GetConf().ProvSphinxImg).command + `
`
		if cluster.GetDockerMinusRm() {
			vm = vm + ` --rm
`
		}
	}
	return vm
}

// TemplateProvisioning: how the collector API provisions it (TemplatedProxy).
func (proxy *SphinxProxy) TemplateProvisioning() proxies.ProxyTemplateProvisioning {
	return proxies.ProxyTemplateProvisioning{ServiceName: proxy.ServiceName, ServerSeparator: " ", Placement: proxies.PlaceOnSphinxAgents, DefinitionWithTemplate: true}
}

// ServiceTemplate is its collector-API service template (getSphinxTemplate).
func (proxy *SphinxProxy) ServiceTemplate(collector opensvc.Collector, servers string, agent opensvc.Host) (string, error) {
	return getSphinxTemplate(proxy.ClusterGroup, collector, servers, agent, proxy)
}
