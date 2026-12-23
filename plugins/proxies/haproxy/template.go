// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package haproxy

import (
	"fmt"
	"log"

	rmcluster "github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/opensvc"
)

func getHaproxyTemplate(cluster *rmcluster.Cluster, collector opensvc.Collector, servers string, agent opensvc.Host, prx *HaproxyProxy) (string, error) {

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

	//conf = conf + `post_provision = {svcmgr} -s {svcpath} push status;{svcmgr} -s {svcpath} compliance fix --attach --moduleset mariadb.svc.mrm.proxy
	//`
	conf = conf + prx.GetInitContainer(collector)
	conf = conf + cluster.GetPodNetTemplate(collector, pod, i)
	conf = conf + getPodDockerHaproxyTemplate(cluster, collector, pod)
	conf = conf + cluster.GetPodPackageTemplate(collector, pod)
	conf = conf + cluster.GetProxiesEnv(collector, servers, agent, prx)
	log.Println(conf)
	return conf, nil
}

func getPodDockerHaproxyTemplate(cluster *rmcluster.Cluster, collector opensvc.Collector, pod string) string {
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
run_image = {env.haproxy_img}
netns = container#00` + pod + `
rm = true
run_args = -v {env.base_dir}/pod` + pod + `/init/checkslave:/usr/bin/checkslave:rw
		-v {env.base_dir}/pod` + pod + `/init/checkmaster:/usr/bin/checkmaster:rw
    -v /etc/localtime:/etc/localtime:ro
    -v {env.base_dir}/pod` + pod + `/etc:/usr/local/etc/haproxy:rw
`
		if rmcluster.DockerMinusRm() {
			vm = vm + ` --rm
`
		}
		// Same gap this templated (collector-API) path shares with
		// OpenSVCGetHaproxyContainerSection before it was fixed: the image's
		// default entrypoint/CMD always launches haproxy.cfg
		// (proxy_cnf_haproxy_runtime_api, no external-check), regardless of
		// haproxy-mode. externalcheck needs haproxy_check.cfg instead -- see
		// the comment on OpenSVCGetHaproxyContainerSection above for why
		// "-db" is required. Kept in sync with that function's override.
		if cluster.Conf.HaproxyMode == "externalcheck" {
			vm = vm + `entrypoint = /bin/sh
command = -c "exec haproxy -W -db -f /usr/local/etc/haproxy/haproxy_check.cfg"
`
		}
	}
	return vm
}

// TemplateProvisioning: how the collector API provisions it (TemplatedProxy).
func (proxy *HaproxyProxy) TemplateProvisioning() rmcluster.ProxyTemplateProvisioning {
	return rmcluster.ProxyTemplateProvisioning{ServiceName: proxy.ServiceName, ServerSeparator: " "}
}

// ServiceTemplate is its collector-API service template (getHaproxyTemplate).
func (proxy *HaproxyProxy) ServiceTemplate(collector opensvc.Collector, servers string, agent opensvc.Host) (string, error) {
	return getHaproxyTemplate(rmcluster.ClusterOf(proxy.ClusterGroup), collector, servers, agent, proxy)
}
