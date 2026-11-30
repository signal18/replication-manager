// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"log"
	"strings"

	"github.com/signal18/replication-manager/opensvc"
)

func (cluster *Cluster) OpenSVCGetSphinxContainerSection(server *SphinxProxy) map[string]string {
	svccontainer := make(map[string]string)
	if server.ClusterGroup.Conf.ProvProxType == "docker" || server.ClusterGroup.Conf.ProvProxType == "podman" || server.ClusterGroup.Conf.ProvProxType == "oci" {
		svccontainer["tags"] = ""
		svccontainer["netns"] = "container#01"
		svccontainer["image"] = "{env.sphinx_img}"
		svccontainer["type"] = server.ClusterGroup.Conf.ProvType
		l := sphinxLayoutOf(cluster.Conf.ProvSphinxImg)
		if server.ClusterGroup.Conf.ProvProxDiskType != "volume" {
			svccontainer["run_args"] = l.runArgs("{env.base_dir}/pod01") + " " + server.ClusterGroup.Conf.ProvProxDockerRunArgs
		} else {
			svccontainer["run_args"] = cluster.Conf.ProvProxDockerRunArgs
			svccontainer["volume_mounts"] = l.mounts("{env.base_dir}/pod01")
		}
		if l.entrypoint != "" {
			svccontainer["entrypoint"] = l.entrypoint
			svccontainer["command"] = l.command
		} else {
			svccontainer["run_command"] = l.command
		}
	}
	return svccontainer
}

// sphinxLayout is where a Sphinx image keeps its configuration, data and logs, and how it starts:
// the 2016 leodido/sphinxsearch image (indexall.sh, its configuration from the proxy moduleset), or
// the official Manticore image (its configuration manticore.conf written by replication-manager,
// writeManticoreConf; the indexer builds the index, then searchd runs in the foreground).
type sphinxLayout struct {
	manticore                   bool
	confDir, dataDirs, logDir   []string
	entrypoint, command         string
	confSub, dataSub, logSubDir string
}

func sphinxLayoutOf(image string) sphinxLayout {
	if isManticoreImage(image) {
		return sphinxLayout{manticore: true, confDir: []string{"/etc/manticoresearch"}, dataDirs: []string{"/var/lib/manticore"}, logDir: []string{"/var/log/manticore"},
			entrypoint: "/bin/sh", command: `-c "indexer --all --config /etc/manticoresearch/manticore.conf; exec searchd --nodetach --config /etc/manticoresearch/manticore.conf"`,
			confSub: "etc/manticoresearch", dataSub: "data", logSubDir: "log"}
	}
	return sphinxLayout{confDir: []string{"/usr/local/etc"}, dataDirs: []string{"/var/lib/sphinx", "/var/idx/sphinx"}, logDir: []string{"/var/log/sphinx"},
		command: "indexall.sh", confSub: "etc/sphinx", dataSub: "data", logSubDir: "log"}
}

// isManticoreImage: the official Manticore image (manticoresearch/manticore, any registry).
func isManticoreImage(image string) bool {
	return strings.Contains(dockerImageRepository(image), "manticoresearch/manticore")
}

func (l sphinxLayout) binds(base string) []string {
	out := []string{"/etc/localtime:/etc/localtime:ro", base + "/" + l.confSub + ":" + l.confDir[0] + ":rw"}
	for _, d := range l.dataDirs {
		out = append(out, base+"/"+l.dataSub+":"+d+":rw")
	}
	return append(out, base+"/"+l.logSubDir+":"+l.logDir[0]+":rw")
}

func (l sphinxLayout) mounts(base string) string { return strings.Join(l.binds(base), " ") }

func (l sphinxLayout) runArgs(base string) string {
	var out []string
	for _, b := range l.binds(base) {
		out = append(out, "-v "+b)
	}
	return strings.Join(out, " ")
}

// manticoreConf is the configuration of the official Manticore image: searchd on the SphinxQL port
// (mysql41, the proxy's port) and the API port 9312 (SphinxSE), and, when prov-sphinx-index-query
// is set, one plain index of that query on the cluster's master, built by the indexer at start.
func manticoreConf(indexName, query, host, port, user, pass, sqlPort, apiPort string) string {
	var b strings.Builder
	if strings.TrimSpace(query) != "" {
		fmt.Fprintf(&b, "source %s_src\n{\n\ttype = mysql\n\tsql_host = %s\n\tsql_port = %s\n\tsql_user = %s\n\tsql_pass = %s\n\tsql_query = %s\n}\n\n", indexName, host, port, user, pass, strings.ReplaceAll(strings.TrimSpace(query), "\n", " "))
		fmt.Fprintf(&b, "index %s\n{\n\tsource = %s_src\n\tpath = /var/lib/manticore/%s\n}\n\n", indexName, indexName, indexName)
	}
	fmt.Fprintf(&b, "searchd\n{\n\tlisten = %s:mysql41\n\tlisten = %s\n\tlog = /var/log/manticore/searchd.log\n\tquery_log = /var/log/manticore/query.log\n\tpid_file = /var/run/manticore/searchd.pid\n\tbinlog_path = /var/lib/manticore\n}\n", sqlPort, apiPort)
	return b.String()
}

func (cluster *Cluster) OpenSVCGetSphinxTaskSection(server *SphinxProxy) map[string]string {
	svccontainer := make(map[string]string)
	svccontainer["schedule"] = cluster.Conf.ProvSphinxCron
	svccontainer["command"] = "{env.base_dir}/{namespace}-{svcname}/pod01/init/reindex.sh"
	svccontainer["user"] = "root"
	svccontainer["run_requires"] = "fs#01(up,stdby up)"
	return svccontainer
}

func (cluster *Cluster) GetSphinxTemplate(collector opensvc.Collector, servers string, agent opensvc.Host, prx *SphinxProxy) (string, error) {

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
	//	conf = conf + `post_provision = {svcmgr} -s {svcpath} push status;{svcmgr} -s {svcpath} compliance fix --attach --moduleset mariadb.svc.mrm.proxy
	//`
	conf = conf + cluster.GetPodNetTemplate(collector, pod, i)
	conf = conf + cluster.GetPodDockerSphinxTemplate(collector, pod)
	conf = conf + cluster.GetPodPackageTemplate(collector, pod)
	conf = conf + `[task0]
schedule = ` + cluster.Conf.ProvSphinxCron + `
command = {env.base_dir}/{namespace}-{svcname}/pod01/init/reindex.sh
user = root
run_requires = fs#01(up,stdby up)

`
	conf = conf + cluster.GetProxiesEnv(collector, servers, agent, prx)

	log.Println(conf)
	return conf, nil
}

func (cluster *Cluster) GetPodDockerSphinxTemplate(collector opensvc.Collector, pod string) string {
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
run_args = --ulimit nofile=262144:262144 ` + sphinxLayoutOf(cluster.Conf.ProvSphinxImg).runArgs("{env.base_dir}/pod"+pod) + `
run_command = ` + sphinxLayoutOf(cluster.Conf.ProvSphinxImg).command + `
`
		if dockerMinusRm {
			vm = vm + ` --rm
`
		}
	}
	return vm
}
