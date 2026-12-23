// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/state"
)

func (cluster *Cluster) OpenSVCUnprovisionProxyService(prx DatabaseProxy) error {
	return cluster.openSVCBackend().Unprovision(cluster.describeOpenSVCProxy(prx), cluster.openSVCProxyHandle(prx))
}

func (cluster *Cluster) OpenSVCStopProxyService(server DatabaseProxy) error {
	return cluster.openSVCBackend().Stop(cluster.describeOpenSVCProxy(server), cluster.openSVCProxyHandle(server), "")
}

func (cluster *Cluster) OpenSVCStartProxyService(server DatabaseProxy) error {
	return cluster.openSVCBackend().Start(cluster.describeOpenSVCProxy(server), cluster.openSVCProxyHandle(server), "")
}

func (cluster *Cluster) OpenSVCAbortProxyService(server DatabaseProxy) error {
	return cluster.openSVCBackend().Abort(cluster.describeOpenSVCProxy(server))
}

func (cluster *Cluster) OpenSVCClearProxyInstanceState(server DatabaseProxy, node string) error {
	return cluster.openSVCBackend().ClearInstanceState(cluster.describeOpenSVCProxy(server), node)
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

	return cluster.openSVCBackendWith(svc).CreateAndProvision(cluster.describeOpenSVCProxy(pri), res)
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
		if err := cluster.openSVCBackendWith(svc).CollectorProxyService(cluster.Name, pri.GetName()); err != nil {
			return err
		}
	}
	cluster.OpenSVCCreateMaps(agent.Node_name)
	srvlist := make([]string, len(cluster.Servers))
	for i, s := range cluster.Servers {
		srvlist[i] = s.Host
	}
	return cluster.openSVCProvisionTemplatedProxy(pri, svc, agent, srvlist)
}

// openSVCProvisionTemplatedProxy pushes a proxy's definition on a v2 agent, or its own service
// template through the collector API (opensvc-use-collector-api), the same way for every proxy:
// what differs, its placement, its server list, its template, the proxy describes
// (TemplatedProxy). A proxy with no template of its own is not provisioned there.
func (cluster *Cluster) openSVCProvisionTemplatedProxy(pri DatabaseProxy, svc opensvc.Collector, agent opensvc.Host, srvlist []string) error {
	t, ok := pri.(TemplatedProxy)
	if !ok {
		return nil
	}
	p := t.TemplateProvisioning()
	agents := svc.ProvProxAgents
	switch p.Placement {
	case PlaceOnDatabaseAgents:
		agents = svc.ProvAgents
	case PlaceOnSphinxAgents:
		agents = cluster.Conf.ProvSphinxAgents
	}
	placed := strings.Contains(agents, agent.Node_name)
	if p.PlacementGatesDefinition {
		if !placed {
			return nil
		}
		if s, ok := pri.(SelfServingProxy); ok && s.AlreadyServing() {
			return nil
		}
	}
	pushDefinition := func() error {
		res, err := cluster.OpenSVCGetProxyTemplateV2(strings.Join(srvlist, " "), pri)
		if err != nil {
			// reported like every other path: the provisioning waits for one result (#2628)
			return err
		}
		return svc.CreateTemplateV2(cluster.Name, p.ServiceName, pri.GetAgent(), res)
	}
	if !cluster.Conf.ProvOpensvcUseCollectorAPI {
		if !p.DefinitionWithTemplate {
			return pushDefinition()
		}
		return nil
	}
	if p.DefinitionWithTemplate {
		if err := pushDefinition(); err != nil {
			return err
		}
	}
	if !placed {
		return nil
	}
	res, err := t.ServiceTemplate(svc, strings.Join(srvlist, p.ServerSeparator), agent)
	if err != nil {
		return err
	}
	return cluster.openSVCBackendWith(svc).ProvisionCollectorTemplate(pri.GetServiceName(), res, agent.Node_id)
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
