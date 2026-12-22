// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/state"
	ini "gopkg.in/ini.v1"
)

func (cluster *Cluster) OpenSVCUnprovisionProxyService(prx DatabaseProxy) error {
	svc := cluster.OpenSVCConnect()
	var opErr error
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		node, err := cluster.FoundProxyAgent(prx)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can't find proxy agent %s, %s", prx.GetId(), err)
			opErr = errors.Join(opErr, err)
		} else {
			for _, service := range node.Svc {
				if prx.GetServiceName() == service.Svc_name {
					idaction, err := svc.UnprovisionService(node.Node_id, service.Svc_id)
					if err != nil {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can't queue unprovision proxy %s, %s", prx.GetId(), err)
						opErr = errors.Join(opErr, err)
						continue
					}

					err = cluster.OpenSVCWaitDequeue(svc, idaction)
					if err != nil {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can't unprovision proxy %s, %s", prx.GetId(), err)
						opErr = errors.Join(opErr, err)
					}
				}
			}
		}
	} else if err := cluster.openSVCPurgeObjects(svc, prx.GetAgent(), cluster.openSVCServiceObjects(prx.GetServiceName(), prx.GetName())...); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not unprovision proxy:  %s ", err)
		opErr = err
	}
	return opErr
}

func (cluster *Cluster) OpenSVCStopProxyService(server DatabaseProxy) error {
	svc := cluster.OpenSVCConnect()
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		service, err := svc.GetServiceFromName(cluster.Name + "/svc/" + server.GetName())
		if err != nil {
			return err
		}
		agent, err := cluster.FoundProxyAgent(server)
		if err != nil {
			return err
		}
		svc.StopService(agent.Node_id, service.Svc_id)
	} else if svc.IsV3() {
		err := svc.StopServiceV3(cluster.Name, server.GetServiceName())
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not stop proxy:  %s ", err)
			return err
		}
	} else {
		err := svc.StopServiceV2(cluster.Name, server.GetServiceName(), server.GetAgent())
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not stop proxy:  %s ", err)
			return err
		}
	}
	return nil
}

func (cluster *Cluster) OpenSVCStartProxyService(server DatabaseProxy) error {
	svc := cluster.OpenSVCConnect()
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		service, err := svc.GetServiceFromName(cluster.Name + "/svc/" + server.GetName())
		if err != nil {
			return err
		}
		agent, err := cluster.FoundProxyAgent(server)
		if err != nil {
			return err
		}
		svc.StartService(agent.Node_id, service.Svc_id)
	} else if svc.IsV3() {
		err := cluster.openSVCStartOrRecoverV3(svc, server.GetServiceName())
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not start proxy:  %s ", err)
			return err
		}
	} else {
		err := svc.StartServiceV2(cluster.Name, server.GetServiceName(), server.GetAgent())
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not start proxy:  %s ", err)
			return err
		}
	}
	return nil
}

func (cluster *Cluster) OpenSVCAbortProxyService(server DatabaseProxy) error {
	svc := cluster.OpenSVCConnect()
	if cluster.Conf.ProvOpensvcUseCollectorAPI || !svc.IsV3() {
		err := ErrOpenSVCAbortNotSupported
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not abort proxy: %s", err)
		return err
	}

	err := svc.AbortServiceV3(cluster.Name, server.GetServiceName())
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not abort proxy: %s", err)
		return err
	}

	return nil
}

func (cluster *Cluster) OpenSVCClearProxyInstanceState(server DatabaseProxy, node string) error {
	svc := cluster.OpenSVCConnect()
	if cluster.Conf.ProvOpensvcUseCollectorAPI || !svc.IsV3() {
		err := ErrOpenSVCClearNotSupported
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not clear proxy instance state: %s", err)
		return err
	}

	agent := server.GetAgent()
	if node != "" {
		agent = node
	}

	err := svc.ClearInstanceV3(agent, server.GetServiceName())
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not clear proxy instance state: %s", err)
		return err
	}

	return nil
}

func (cluster *Cluster) OpenSVCProvisionProxyV3(pri DatabaseProxy, svc opensvc.Collector, agent opensvc.Host) error {
	err := cluster.OpenSVCCreateMaps(agent.Node_name)
	if perr := cluster.openSVCEnsureSensorPrerequisites(svc); perr != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "Proxy %s sensor prerequisites not published: %s", pri.GetName(), perr)
	}
	if err != nil {
		return err
	}

	srvlist := make([]string, len(cluster.Servers))
	for i, s := range cluster.Servers {
		srvlist[i] = s.Host
	}

	res, err := cluster.OpenSVCGetProxyTemplateV3(strings.Join(srvlist, " "), pri)
	if err != nil {
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "%s", templateForLog(string(res)))

	templatefile := filepath.Join(pri.GetDatadir(), "opensvc_template.ini")
	if werr := os.WriteFile(templatefile, res, 0600); werr != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "Failed to write template file %s: %s", templatefile, werr)
	}

	pri.SetTemplateMD5(misc.GetMD5HashFromBytes(res))

	body, err := svc.CreateTemplateV3(cluster.Name, pri.GetServiceName(), pri.GetAgent(), res)
	if err != nil {
		if !isOpenSVCAlreadyExists(err) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not provision proxy:  %s ", err)
			return err
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Proxy template already exists, reusing existing template: %s", pri.GetServiceName())
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Template created with response: %s", body)
	}

	delay := normalizeOpenSVCV3ProvisionDelay(cluster.Conf.ProvOpensvcV3ProvisionDelay)
	time.Sleep(time.Duration(delay) * time.Second)

	return svc.ProvisionServiceV3(cluster.Name, pri.GetServiceName())
}

func (cluster *Cluster) OpenSVCProvisionProxyService(pri DatabaseProxy) error {
	svc := cluster.OpenSVCConnect()
	agent, err := cluster.FoundProxyAgent(pri)
	if err != nil {
		return err
	}

	if !cluster.Conf.ProvOpensvcUseCollectorAPI && svc.IsV3() {
		err = cluster.OpenSVCProvisionProxyV3(pri, svc, agent)
		if err != nil {
			return err
		}
		return nil
	}

	// Unprovision if already in OpenSVC
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		var idsrv string
		mysrv, err := svc.GetServiceFromName(cluster.Name + "/svc/" + pri.GetName())
		if err == nil {
			idsrv = mysrv.Svc_id
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Found existing service %s service %s", cluster.Name+"/"+pri.GetName(), idsrv)

		} else {
			idsrv, err = svc.CreateService(cluster.Name+"/svc/"+pri.GetName(), "MariaDB")
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can't create OpenSVC proxy service")
				return err
			}
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Attaching internal id  %s to opensvc service id %s", cluster.Name+"/"+pri.GetName(), idsrv)

		err = svc.DeleteServiceTags(idsrv)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can't delete service tags")
			return err
		}
		taglist := strings.Split(svc.ProvProxTags, ",")
		svctags, _ := svc.GetTags()
		for _, tag := range taglist {
			idtag, err := svc.GetTagIdFromTags(svctags, tag)
			if err != nil {
				idtag, _ = svc.CreateTag(tag)
			}
			svc.SetServiceTag(idtag, idsrv)
		}
	}
	cluster.OpenSVCCreateMaps(agent.Node_name)
	srvlist := make([]string, len(cluster.Servers))
	for i, s := range cluster.Servers {
		srvlist[i] = s.Host
	}
	if prx, ok := pri.(*MaxscaleProxy); ok {
		if !cluster.Conf.ProvOpensvcUseCollectorAPI {
			res, err := cluster.OpenSVCGetProxyTemplateV2(strings.Join(srvlist, " "), prx)
			if err != nil {
				return err
			}
			err = svc.CreateTemplateV2(cluster.Name, prx.ServiceName, prx.Agent, res)
			if err != nil {
				return err
			}
		} else {
			if strings.Contains(svc.ProvProxAgents, agent.Node_name) {
				res, err := cluster.GetMaxscaleTemplate(svc, strings.Join(srvlist, " "), agent, prx)
				if err != nil {
					return err
				}
				idtemplate, err := svc.CreateTemplate(prx.GetServiceName(), res)
				if err != nil {
					return err
				}

				idaction, _ := svc.ProvisionTemplate(idtemplate, agent.Node_id, prx.GetServiceName())
				cluster.OpenSVCWaitDequeue(svc, idaction)
				task := svc.GetAction(strconv.Itoa(idaction))
				if task != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "%s", task.Stderr)
				} else {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can't fetch task")
				}
			}
		}
	}
	if prx, ok := pri.(*MariadbShardProxy); ok {
		if strings.Contains(svc.ProvProxAgents, agent.Node_name) {
			// Source name will equal to cluster name
			srv, _ := cluster.newServerMonitor(prx.GetHost()+":"+prx.GetPort(), prx.User, prx.Pass, true, cluster.GetDomain(), cluster.Name)
			err := srv.Refresh()
			if err == nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "Can connect to requested signal18 sharding proxy")
				//that's ok a sharding proxy can be decalre in multiple cluster , should not block provisionning
				return nil
			}
			srv.ClusterGroup = cluster
			if !cluster.Conf.ProvOpensvcUseCollectorAPI {
				res, err := cluster.OpenSVCGetProxyTemplateV2(strings.Join(srvlist, " "), prx)
				if err != nil {
					return err
				}
				err = svc.CreateTemplateV2(cluster.Name, prx.ServiceName, prx.Agent, res)
				if err != nil {
					return err
				}
			} else {
				res, err := cluster.GetShardproxyTemplate(svc, strings.Join(srvlist, " "), agent, prx)
				if err != nil {
					return err
				}
				idtemplate, err := svc.CreateTemplate(prx.GetServiceName(), res)
				if err != nil {
					return err
				}

				idaction, _ := svc.ProvisionTemplate(idtemplate, agent.Node_id, prx.GetServiceName())
				cluster.OpenSVCWaitDequeue(svc, idaction)
				task := svc.GetAction(strconv.Itoa(idaction))
				if task != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "%s", task.Stderr)
				} else {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can't fetch task")
				}
			}
		}
	}
	if prx, ok := pri.(*HaproxyProxy); ok {
		if !cluster.Conf.ProvOpensvcUseCollectorAPI {
			res, err := cluster.OpenSVCGetProxyTemplateV2(strings.Join(srvlist, " "), prx)
			if err != nil {
				return err
			}
			err = svc.CreateTemplateV2(cluster.Name, prx.ServiceName, prx.Agent, res)
			if err != nil {
				return err
			}
		} else {
			if strings.Contains(svc.ProvProxAgents, agent.Node_name) {
				res, err := cluster.GetHaproxyTemplate(svc, strings.Join(srvlist, " "), agent, prx)
				if err != nil {
					return err
				}
				idtemplate, err := svc.CreateTemplate(prx.GetServiceName(), res)
				if err != nil {
					return err
				}

				idaction, _ := svc.ProvisionTemplate(idtemplate, agent.Node_id, prx.GetServiceName())
				cluster.OpenSVCWaitDequeue(svc, idaction)
				task := svc.GetAction(strconv.Itoa(idaction))
				if task != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "%s", task.Stderr)
				} else {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can't fetch task")
				}
			}
		}
	}
	if prx, ok := pri.(*SphinxProxy); ok {
		if !cluster.Conf.ProvOpensvcUseCollectorAPI {
		} else {
			res, err := cluster.OpenSVCGetProxyTemplateV2(strings.Join(srvlist, " "), prx)
			if err != nil {
				return err
			}
			err = svc.CreateTemplateV2(cluster.Name, prx.ServiceName, prx.Agent, res)
			if err != nil {
				return err
			}
			if strings.Contains(cluster.Conf.ProvSphinxAgents, agent.Node_name) {
				res, err := cluster.GetSphinxTemplate(svc, strings.Join(srvlist, " "), agent, prx)
				if err != nil {
					return err
				}
				idtemplate, err := svc.CreateTemplate(prx.GetServiceName(), res)
				if err != nil {
					return err
				}

				idaction, _ := svc.ProvisionTemplate(idtemplate, agent.Node_id, prx.GetServiceName())
				cluster.OpenSVCWaitDequeue(svc, idaction)
				task := svc.GetAction(strconv.Itoa(idaction))
				if task != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "%s", task.Stderr)
				} else {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can't fetch task")
				}
			}
		}
	}
	if prx, ok := pri.(*ProxySQLProxy); ok {
		if !cluster.Conf.ProvOpensvcUseCollectorAPI {
			res, err := cluster.OpenSVCGetProxyTemplateV2(strings.Join(srvlist, " "), prx)
			if err != nil {
				// reported like every other path: the provisioning waits for one result (#2628)
				return err
			}
			err = svc.CreateTemplateV2(cluster.Name, prx.ServiceName, prx.Agent, res)
			if err != nil {
				return err
			}
		} else {

			if strings.Contains(svc.ProvAgents, agent.Node_name) {
				res, err := cluster.GetProxysqlTemplate(svc, strings.Join(srvlist, ","), agent, prx)
				if err != nil {
					return err
				}
				idtemplate, err := svc.CreateTemplate(prx.GetServiceName(), res)
				if err != nil {
					return err
				}

				idaction, _ := svc.ProvisionTemplate(idtemplate, agent.Node_id, prx.GetServiceName())
				cluster.OpenSVCWaitDequeue(svc, idaction)
				task := svc.GetAction(strconv.Itoa(idaction))
				if task != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "%s", task.Stderr)
				} else {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can't fetch task")
				}
			}
		}
	}
	return nil
}

func (cluster *Cluster) OpenSVCGetProxyTemplateSectionMap(servers string, pri DatabaseProxy) map[string]map[string]string {
	svcsection := make(map[string]map[string]string)
	svcsection["DEFAULT"] = pri.OpenSVCGetProxyDefaultSection()
	svcsection["ip#01"] = cluster.OpenSVCGetNetSection()
	if cluster.Conf.ProvProxDiskType != "volume" {
		svcsection["disk#0000"] = cluster.OpenSVCGetDiskZpoolDockerPrivateSection()
		svcsection["disk#00"] = cluster.OpenSVCGetDiskLoopbackDockerPrivateSection()
		svcsection["disk#01"] = cluster.OpenSVCGetDiskLoopbackPodSection()
		svcsection["disk#0001"] = cluster.OpenSVCGetDiskLoopbackSnapshotPodSection()
		svcsection["fs#00"] = cluster.OpenSVCGetFSDockerPrivateSection()
		svcsection["fs#01"] = cluster.OpenSVCGetFSPodSection()
	} else {
		if cluster.Conf.ProvDockerDaemonPrivate {
			svcsection["volume#00"] = cluster.OpenSVCGetVolumeDockerSection()
		}
		svcsection["volume#01"] = cluster.OpenSVCGetProxyVolumeDataSection()
	}

	svcsection["container#01"] = cluster.OpenSVCGetNamespaceContainerSection(cluster.proxyStartTimeout())
	svcsection["container#02"] = cluster.OpenSVCGetInitContainerSection(pri.GetPort())

	// APU (Compute) sensor sidecar: proxies are stateless and consume Compute, so they
	// report their cgroup usage to the ResourceManager like the DB jobs container does.
	if cluster.Conf.MonitoringSystemResources {
		svcsection["container#sensor"] = cluster.OpenSVCGetSensorContainerSection(string(KindProxy), pri.GetName())
	}

	svcsection["volume#02"] = cluster.OpenSVCGetShardProxyVolumeSecret()

	cluster.openSVCAddProxyKindSections(svcsection, pri)

	// Every proxy family's container#prx: the start timeout, the orchestrator default
	// being 5s (#1924). Here, on the section map, so the v2 and v3 templates both carry it.
	if c, ok := svcsection["container#prx"]; ok {
		c["start_timeout"] = cluster.proxyStartTimeout()
		c["pull_timeout"] = cluster.proxyStartTimeout() // the image pull after a purge, same budget
	}

	svcsection["env"] = cluster.OpenSVCGetProxyEnvSection(servers, pri)

	return svcsection
}

func (cluster *Cluster) OpenSVCGetProxyTemplateV2(servers string, pri DatabaseProxy) ([]byte, error) {
	svcsection := cluster.OpenSVCGetProxyTemplateSectionMap(servers, pri)

	svcsectionJson, err := json.MarshalIndent(svcsection, "", "\t")
	if err != nil {
		return []byte(""), err
	}
	return svcsectionJson, nil
}

func (cluster *Cluster) OpenSVCGetProxyTemplateV3(servers string, pri DatabaseProxy) ([]byte, error) {
	svcsection := cluster.OpenSVCGetProxyTemplateSectionMap(servers, pri)
	// the cluster's only proxy is placed for failover, like an active-passive database (#2289);
	// on v3 only, as the database placement: its pool lookup has a deadline there
	if cluster.proxyFailoverPlacement() {
		pools, err := cluster.OpenSVCGetPoolInfoList()
		cluster.applyProxyFailoverPlacement(svcsection, pri, pools, err)
	}

	cfg := ini.Empty()

	sectionNames := make([]string, 0, len(svcsection))
	for k := range svcsection {
		sectionNames = append(sectionNames, k)
	}
	sort.Strings(sectionNames)

	for _, sectionName := range sectionNames {
		kv := svcsection[sectionName]
		sec, err := cfg.NewSection(sectionName)
		if err != nil {
			return nil, err
		}
		keys := make([]string, 0, len(kv))
		for k := range kv {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			_, err := sec.NewKey(k, kv[k])
			if err != nil {
				return nil, err
			}
		}
	}

	var buf bytes.Buffer
	_, err := cfg.WriteTo(&buf)
	if err != nil {
		return nil, err
	}

	return buf.Bytes(), nil
}

func (cluster *Cluster) OpenSVCGetProxyVolumeDataSection() map[string]string {
	svcvol := make(map[string]string)
	svcvol["name"] = "{name}"
	svcvol["pool"] = cluster.Conf.ProvProxVolumeData
	svcvol["size"] = "{env.size}"
	return svcvol
}

func (cluster *Cluster) FoundProxyAgent(proxy DatabaseProxy) (opensvc.Host, error) {
	svc := cluster.OpenSVCConnect()
	agents, err := svc.GetNodes()
	if err != nil {
		cluster.SetState("ERR00082", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00082"], err), ErrFrom: "TOPO"})
	}
	var clusteragents []opensvc.Host
	var agent opensvc.Host
	for _, node := range agents {
		if strings.Contains(svc.ProvProxAgents, node.Node_name) {
			clusteragents = append(clusteragents, node)
		}
	}
	if len(clusteragents) == 0 {
		return agent, errors.New("Indice not found in proxies agent list")
	}
	for i, srv := range cluster.Proxies {
		if srv.GetId() == proxy.GetId() {
			return clusteragents[i%len(clusteragents)], nil
		}
	}
	return agent, errors.New("Indice not found in proxies agent list")
}

func (cluster *Cluster) OpenSVCGetProxyEnvSection(servers string, prx DatabaseProxy) map[string]string {
	ips := strings.Split(cluster.Conf.ProvProxGateway, ".")
	masks := strings.Split(cluster.Conf.ProvProxNetmask, ".")
	for i, mask := range masks {
		if mask == "0" {
			ips[i] = "0"
		}
	}
	network := strings.Join(ips, ".")

	if cluster.Conf.ExtProxyVIP != "" && cluster.Conf.ProvProxRouteAddr == "" {
		cluster.Conf.ProvProxRouteAddr, cluster.Conf.ProvProxRoutePort = misc.SplitHostPort(cluster.Conf.ExtProxyVIP)
	}
	svcenv := make(map[string]string)
	svcenv["nodes"] = prx.GetAgent()
	svcenv["base_dir"] = "/srv/{namespace}-{svcname}"
	svcenv["size"] = cluster.provProxyDiskSizeForOpenSVC()
	svcenv["ip_pod01"] = prx.GetHost()
	svcenv["port_pod01"] = prx.GetPort()
	svcenv["network"] = network
	svcenv["gateway"] = cluster.Conf.ProvProxGateway
	svcenv["netmask"] = cluster.Conf.ProvProxNetmask
	svcenv["sphinx_img"] = cluster.Conf.ProvSphinxImg
	svcenv["sphinx_mem"] = cluster.Conf.ProvSphinxMem
	svcenv["sphinx_max_children"] = cluster.Conf.ProvSphinxMaxChildren
	svcenv["haproxy_img"] = cluster.Conf.ProvProxHaproxyImg
	svcenv["proxysql_img"] = cluster.ProxysqlImage()
	svcenv["maxscale_img"] = cluster.Conf.ProvProxMaxscaleImg
	svcenv["shardproxy_img"] = cluster.Conf.ProvProxShardingImg
	svcenv["maxscale_maxinfo_port"] = strconv.Itoa(cluster.Conf.MxsMaxinfoPort)
	svcenv["vip_addr"] = cluster.Conf.ProvProxRouteAddr
	svcenv["vip_port"] = cluster.Conf.ProvProxRoutePort
	svcenv["vip_netmask"] = cluster.Conf.ProvProxRouteMask
	svcenv["port_rw"] = strconv.Itoa(prx.GetWritePort())
	svcenv["port_rw_split"] = strconv.Itoa(prx.GetReadWritePort())
	svcenv["port_r_lb"] = strconv.Itoa(prx.GetReadPort())
	svcenv["port_http"] = "80"
	svcenv["backend_ips"] = servers
	svcenv["port_binlog"] = strconv.Itoa(cluster.Conf.MxsBinlogPort)
	svcenv["port_telnet"] = prx.GetPort()
	svcenv["port_admin"] = prx.GetPort()
	svcenv["user_admin"] = prx.GetUser()
	svcenv["mrm_api_addr"] = cluster.Conf.MonitorAddress + ":" + cluster.Conf.HttpPort
	svcenv["mrm_cluster_name"] = cluster.GetClusterName()
	// APU compute sensor identity (kind=proxy). NON-secret only: the derived `system`
	// API key is NOT put in svcenv (config is pushed to git) -- it goes via the OpenSVC
	// secret channel (secrets_environment), like the DB's MYSQL_ROOT_PASSWORD.
	svcenv["sensor_kind"] = string(KindProxy)
	svcenv["sensor_name"] = prx.GetName()

	return svcenv
}

func (cluster *Cluster) GetProxiesEnv(collector opensvc.Collector, servers string, agent opensvc.Host, prx DatabaseProxy) string {
	i := 0
	ipPods := ""
	//if !cluster.Conf.ProvNetCNI {
	ipPods = ipPods + `ip_pod` + fmt.Sprintf("%02d", i+1) + ` = ` + prx.GetHost() + `
	`
	portPods := `port_pod` + fmt.Sprintf("%02d", i+1) + ` = ` + prx.GetPort() + `
`
	/*} else {
		ipPods = ipPods + `ip_pod` + fmt.Sprintf("%02d", i+1) + ` = 0.0.0.0`
	}
	ips := strings.Split(collector.ProvProxNetGateway, ".")
	masks := strings.Split(collector.ProvProxNetMask, ".")
	for i, mask := range masks {
			if mask == "0" {
				ips[i] = "0"
			}
		}
		network := strings.Join(ips, ".")
	*/
	if cluster.Conf.ExtProxyVIP != "" && cluster.Conf.ProvProxRouteAddr == "" {
		cluster.Conf.ProvProxRouteAddr, cluster.Conf.ProvProxRoutePort = misc.SplitHostPort(cluster.Conf.ExtProxyVIP)
	}

	conf := `
[env]
nodes = ` + agent.Node_name + `
size = ` + collector.ProvProxDisk + `
` + ipPods + `
` + portPods + `
sphinx_img = ` + cluster.Conf.ProvSphinxImg + `
sphinx_mem = ` + cluster.Conf.ProvSphinxMem + `
sphinx_max_children = ` + cluster.Conf.ProvSphinxMaxChildren + `
haproxy_img = ` + collector.ProvProxDockerHaproxyImg + `
proxysql_img = ` + collector.ProvProxDockerProxysqlImg + `
maxscale_img = ` + collector.ProvProxDockerMaxscaleImg + `
maxscale_maxinfo_port =` + strconv.Itoa(cluster.Conf.MxsMaxinfoPort) + `
vip_addr = ` + cluster.Conf.ProvProxRouteAddr + `
vip_port  = ` + cluster.Conf.ProvProxRoutePort + `
vip_netmask =  ` + cluster.Conf.ProvProxRouteMask + `
port_rw = ` + strconv.Itoa(prx.GetWritePort()) + `
port_rw_split =  ` + strconv.Itoa(prx.GetReadWritePort()) + `
port_r_lb =  ` + strconv.Itoa(prx.GetReadPort()) + `
port_http = 80
base_dir = /srv/{namespace}-{svcname}
backend_ips = ` + servers + `
port_binlog = ` + strconv.Itoa(cluster.Conf.MxsBinlogPort) + `
port_telnet = ` + prx.GetPort() + `
port_admin = ` + prx.GetPort() + `
user_admin = ` + prx.GetUser() + `
password_admin = ` + prx.GetPass() + `
mrm_api_addr = ` + cluster.Conf.MonitorAddress + ":" + cluster.Conf.HttpPort + `
mrm_cluster_name = ` + cluster.GetClusterName() + `
`

	return conf
}

func (server *Proxy) OpenSVCGetProxyDefaultSection() map[string]string {
	cluster := server.ClusterGroup
	svcdefault := make(map[string]string)
	svcdefault["nodes"] = server.Agent
	if cluster.Conf.ProvProxDiskPool == "zpool" && cluster.Conf.ProvProxAgentsFailover != "" {
		svcdefault["nodes"] = server.Agent + " " + cluster.Conf.ProvProxAgentsFailover
		svcdefault["cluster_type"] = "failover"
		svcdefault["rollback"] = "true"
		svcdefault["orchestrate"] = "start"
	} else {
		svcdefault["flex_primary"] = server.Agent
		svcdefault["rollback"] = "false"
		svcdefault["orchestrate"] = "ha"
	}
	svcdefault["app"] = cluster.Conf.ProvCodeApp
	svcdefault["priority"] = openSVCPriorityProxy
	if cluster.Conf.ProvProxType == "docker" {
		if cluster.Conf.ProvDockerDaemonPrivate {
			svcdefault["docker_daemon_private"] = "true"
			if cluster.Conf.ProvProxDiskType != "volume" {
				svcdefault["docker_data_dir"] = "{env.base_dir}/docker"

			} else {
				svcdefault["docker_data_dir"] = "{name}-docker/docker"
			}
			if cluster.Conf.ProvProxDiskPool == "zpool" {
				svcdefault["docker_daemon_args"] = " --storage-driver=zfs"
			} else {
				svcdefault["docker_daemon_args"] = " --storage-driver=overlay"
			}
		} else {
			svcdefault["docker_daemon_private"] = "false"
		}

	}
	return svcdefault
}

// provProxyDiskSizeForOpenSVC is prov-proxy-disk-size as an OpenSVC size, the proxy side of
// #1897: the setting carries its unit ("20G"), a hard-coded "g" gave "20Gg", a volume of
// size 0 and "fs#0: provision: create: exit status 1" on every HAProxy of a cluster created
// through the API (tamarin, pg-active-passive, 2026-10-07). Gigabytes, rounded down, at least 1.
func (cluster *Cluster) provProxyDiskSizeForOpenSVC() string {
	gb, err := config.ParseUnitMeasurementToInt("G,bytes,required", cluster.Conf.ProvProxDisk, true)
	if err != nil || gb < 1 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "prov-proxy-disk-size %q is not a size (%v): 1g used", cluster.Conf.ProvProxDisk, err)
		gb = 1
	}
	return strconv.Itoa(gb) + "g"
}

// openSVCAddProxyKindSections adds to a proxy's section map what the proxy describes of itself
// (#2691): its container (ContainerProxy), the engines bundle it needs (EnginesBundleProxy), its
// scheduled task (ScheduledTaskProxy). The rendering is the same for every proxy.
func (cluster *Cluster) openSVCAddProxyKindSections(svcsection map[string]map[string]string, pri DatabaseProxy) {
	if b, ok := pri.(EnginesBundleProxy); ok {
		engines := b.EnginesBundle()
		if section := cluster.openSVCGetEnginesBundleContainerSection(engines, "{env."+b.EnginesBundleImage()+"}"); len(section) > 0 {
			svcsection["container#04"] = section
			if vol := svcsection["volume#01"]; vol != nil {
				vol["directories"] = strings.TrimSpace(vol["directories"] + " " + enginesBundleVolumeDir)
			}
		}
		if c, ok := pri.(ContainerProxy); ok {
			svcsection["container#prx"] = cluster.openSVCProxyContainerSection(c.ProxyContainer())
		}
		openSVCAddEnginesBundleToDBContainer(svcsection["container#prx"], engines)
	} else if c, ok := pri.(ContainerProxy); ok {
		svcsection["container#prx"] = cluster.openSVCProxyContainerSection(c.ProxyContainer())
	}
	if t, ok := pri.(ScheduledTaskProxy); ok {
		svcsection["task#01"] = openSVCProxyTaskSection(t.ScheduledTask())
	}
}

// openSVCProxyContainerSection renders a proxy's container (ProxyContainer) as its container#prx:
// nothing when the proxies are not containers (prov-proxy-type other than docker, podman, oci).
func (cluster *Cluster) openSVCProxyContainerSection(c ProxyContainer) map[string]string {
	svccontainer := make(map[string]string)
	conf := cluster.Conf
	if conf.ProvProxType != "docker" && conf.ProvProxType != "podman" && conf.ProvProxType != "oci" {
		return svccontainer
	}
	svccontainer["tags"] = ""
	svccontainer["netns"] = "container#01"
	image := "{env." + c.Image + "}"
	if c.ImageLeadingSpace {
		image = " " + image
	}
	svccontainer["image"] = image
	if !c.KeepStopped {
		svccontainer["rm"] = "true"
	}
	svccontainer["type"] = conf.ProvType
	if conf.ProvProxDiskType != "volume" {
		var args []string
		for _, b := range c.PodBinds {
			args = append(args, "-v "+openSVCProxyBind(b, false))
		}
		runArgs := c.PodRunArgsPrefix + strings.Join(args, " ")
		if c.PodRunArgsOwn {
			runArgs += "\n"
		} else {
			runArgs += " " + conf.ProvProxDockerRunArgs
		}
		svccontainer["run_args"] = runArgs
	} else {
		var mounts []string
		for _, b := range c.VolumeBinds {
			mounts = append(mounts, openSVCProxyBind(b, true))
		}
		svccontainer["volume_mounts"] = strings.Join(mounts, " ")
		svccontainer["run_args"] = c.VolumeRunArgs + conf.ProvProxDockerRunArgs
		if c.VolumeSecretsEnvironment != "" {
			svccontainer["secrets_environment"] = c.VolumeSecretsEnvironment
		}
		if c.VolumeEnvironment != "" {
			svccontainer["environment"] = c.VolumeEnvironment
		}
	}
	if c.Entrypoint != "" {
		svccontainer["entrypoint"] = c.Entrypoint
		svccontainer["command"] = c.Command
	}
	if c.RunCommand != "" {
		svccontainer["run_command"] = c.RunCommand
	}
	return svccontainer
}

// openSVCProxyBind renders one mount: the service's files are {name}/ on its data volume,
// {env.base_dir}/pod01/ in its pod directory.
func openSVCProxyBind(b ProxyBind, volume bool) string {
	var src string
	switch b.Root {
	case BindHost:
		src = b.Path
	case BindService:
		if volume {
			src = "{name}/" + b.Path
		} else {
			src = "{env.base_dir}/pod01/" + b.Path
		}
	case BindPod:
		src = "{env.base_dir}/pod01/" + b.Path
	case BindName:
		src = "{name}/" + b.Path
	}
	return src + ":" + b.Target + ":" + b.Mode
}

// openSVCProxyTaskSection renders a proxy's scheduled task as its task#01, once its filesystem runs.
func openSVCProxyTaskSection(t ProxyTask) map[string]string {
	return map[string]string{
		"schedule":     t.Schedule,
		"command":      "{env.base_dir}/{namespace}-{svcname}/pod01/" + t.Path,
		"user":         t.User,
		"run_requires": "fs#01(up,stdby up)",
	}
}
