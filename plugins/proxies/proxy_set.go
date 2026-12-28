// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//
//	Stephane Varoqui  <svaroqui@gmail.com>
//
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.
package proxies

import (
	"hash/crc64"
	"os"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/misc"
)

// SetID hashes cluster/name/write-port -- the same (address, write-port)
// pair the API/URL layer already resolves proxies by, so the Id stays
// stable across upgrades (no reprovision/restart ever changes a proxy's
// Id). Two different proxy families sharing the same name and write port
// within one cluster would hash to the same Id; AddProxy (cluster.go)
// blocks that at registration time instead of silently letting
// GetProxyFromName (prx_get.go) resolve to whichever one happens to come
// first in cluster.Proxies.
func (p *Proxy) SetID() {
	cluster := p.ClusterGroup
	p.Id = "px" + strconv.FormatUint(
		crc64.Checksum([]byte(cluster.GetName()+p.Name+":"+strconv.Itoa(p.WritePort)), cluster.GetCrcTable()),
		10)
}

func (p *Proxy) SetLock() {
	p.Lock.Lock()
}

// SetVersion sets Version under p.Lock. Refresh() implementations on
// several proxy types (ExternalProxy, MariadbShardProxy, ProxySQLProxy,
// HaproxyProxy, ProxyJanitor, Sphinx) reassign Version every refresh
// cycle; GetAppsSubstitutionJSon's buildProxySubstitutionView reads it
// concurrently from a different goroutine (refreshProxies runs
// independently of app-refresh workers). Locking inside the setter/getter
// (see GetVersion) means callers never manually pair SetLock()/DelLock()
// around this field -- a manual pairing left the lock permanently held if
// anything between the calls ever panicked or returned early.
func (p *Proxy) SetVersion(v string) {
	p.Lock.Lock()
	defer p.Lock.Unlock()
	p.Version = v
}

// TODO: clarify where this is used, can maybe be replaced with a Getter
func (proxy *Proxy) SetServiceName(namespace string) {
	proxy.ServiceName = namespace + "/svc/" + proxy.Name
}

func (proxy *Proxy) SetStaging(staging bool) {
	proxy.IsStaging = staging
}

func (proxy *Proxy) SetTemplateMD5(md5 string) {
	proxy.TemplateMD5Prov = md5
	proxy.TemplateMD5 = md5
}

func (proxy *Proxy) SetPlacement(k int, ProvAgents string, SlapOSDBPartitions string, ProxysqlHostsIPV6 string, Weights string) {
	slapospartitions := strings.Split(SlapOSDBPartitions, ",")
	agents := strings.Split(ProvAgents, ",")
	ipv6hosts := strings.Split(ProxysqlHostsIPV6, ",")
	weights := strings.Split(Weights, ",")
	if k < len(slapospartitions) {
		proxy.SlapOSDatadir = slapospartitions[k]
	}
	if ProvAgents != "" {
		proxy.Agent = agents[k%len(agents)]
	}
	if Weights != "" {
		proxy.Weight = weights[k%len(weights)]
	}

	if k < len(ipv6hosts) {
		proxy.HostIPV6 = ipv6hosts[k]
	}

	// Only probe the working agent for already-provisioned services to avoid
	// network calls (and spurious warnings) during initial placement.
	if proxy.HasProvisionCookie() {
		if err := proxy.GetWorkingOrchestratorNode(); err != nil {
			cluster := proxy.ClusterGroup
			if cluster != nil {
				cluster.LogModulePrintf(cluster.GetConf().Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "Can not resolve working orchestrator node for proxy %s: %s", proxy.GetURL(), err)
			}
		}
	}
}

func (proxy *Proxy) SetDataDir() {
	if proxy.Host != "" {
		proxy.Datadir = proxy.ClusterGroup.GetConf().WorkingDir + "/" + proxy.ClusterGroup.GetName() + "/" + proxy.Host + "_" + proxy.Port
		if _, err := os.Stat(proxy.Datadir); os.IsNotExist(err) {
			os.MkdirAll(proxy.Datadir, os.ModePerm)
			os.MkdirAll(proxy.Datadir+"/log", os.ModePerm)
			os.MkdirAll(proxy.Datadir+"/var", os.ModePerm)
			os.MkdirAll(proxy.Datadir+"/init", os.ModePerm)
			os.MkdirAll(proxy.Datadir+"/bck", os.ModePerm)
		}
	}
}

func (proxy *Proxy) createCookie(key string) error {
	newFile, err := os.Create(proxy.Datadir + "/@" + key)
	cluster := proxy.ClusterGroup
	defer newFile.Close()
	if err != nil {
		cluster.LogModulePrintf(cluster.GetConf().Verbose, config.ConstLogModProxy, config.LvlDbg, "Create cookie (%s) %s", key, err)
	}
	return err
}

func (proxy *Proxy) SetProvisionCookie() error {
	return proxy.createCookie("cookie_prov")
}

func (proxy *Proxy) SetUnprovisionCookie() error {
	return proxy.createCookie("cookie_unprov")
}

func (proxy *Proxy) SetWaitStartCookie() error {
	return proxy.createCookie("cookie_waitstart")
}

func (proxy *Proxy) SetWaitStopCookie() error {
	return proxy.createCookie("cookie_waitstop")
}

func (proxy *Proxy) SetRestartCookie() error {
	return proxy.createCookie("cookie_restart")
}

func (proxy *Proxy) SetReprovCookie() error {
	return proxy.createCookie("cookie_reprov")
}

func (proxy *Proxy) SetConfigCookie() error {
	return proxy.createCookie("cookie_config")
}

func (proxy *Proxy) SetConfigRefreshCookie() error {
	return proxy.createCookie("cookie_configrefresh")
}

func (proxy *Proxy) SetNoConfigFetchCookie() error {
	return proxy.createCookie("cookie_noconfigfetch")
}

func (p *Proxy) SetPrevState(state string) {
	p.PrevState = state
}

func (p *Proxy) SetSuspect() {
	p.State = config.ConstStateSuspect
}

func (p *Proxy) SetFailCount(c int) {
	p.FailCount = c
}

func (p *Proxy) SetCredential(credential string) {
	p.User, p.Pass = misc.SplitPair(credential)
}

func (p *Proxy) SetState(v string) {
	p.State = v
}

func (p *Proxy) SetCluster(c Cluster) {
	p.ClusterGroup = c
}
