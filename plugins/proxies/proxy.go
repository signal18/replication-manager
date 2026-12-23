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

// Package proxies is the proxy interface of replication-manager: DatabaseProxy, the capability
// interfaces a proxy adds (capability.go), the base every implementation embeds (Proxy), the
// registry of the implementations (registry.go) and the cluster as a proxy sees it (Cluster,
// cluster.go). Each subdirectory plugins/proxies/<name> is one implementation; it imports this
// package and never the cluster package, which implements Cluster. plugins/proxies/builtin links
// the built-in implementations into the binary. Design:
// doc/implementation/plugins/proxies/PACKAGE_SPLIT.md.
package proxies

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/graphite"
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"github.com/signal18/replication-manager/router/myproxy"
	"github.com/signal18/replication-manager/router/proxysql"
	"github.com/spf13/pflag"
)

// Proxy defines a proxy
type Proxy struct {
	DatabaseProxy
	Id              string               `json:"id" groups:"apps"`
	Name            string               `json:"name" groups:"apps"`
	Type            string               `json:"type" groups:"apps"`
	Host            string               `json:"host"groups:"apps"`
	HostIPV6        string               `json:"hostIPV6"`
	Port            string               `json:"port" groups:"apps"`
	User            string               `json:"-"`
	Pass            string               `json:"-"`
	WritePort       int                  `json:"writePort" groups:"apps"`
	ReadPort        int                  `json:"readPort" groups:"apps"`
	ReadWritePort   int                  `json:"readWritePort" groups:"apps"`
	ReaderHostgroup int                  `json:"readerHostGroup"`
	WriterHostgroup int                  `json:"writerHostGroup"`
	BackendsWrite   []Backend            `json:"backendsWrite"`
	BackendsRead    []Backend            `json:"backendsRead"`
	Version         string               `json:"version" groups:"apps"`
	InternalProxy   *myproxy.Server      `json:"internalProxy"`
	ShardProxy      OwnServer            `json:"shardProxy"`
	ClusterGroup    Cluster              `json:"-"`
	Datadir         string               `json:"datadir"`
	QueryRules      []proxysql.QueryRule `json:"queryRules"`
	State           string               `json:"state"`
	PrevState       string               `json:"prevState"`
	FailCount       int                  `json:"failCount"`
	SlapOSDatadir   string               `json:"slaposDatadir"`
	Process         *os.Process          `json:"process" swaggerignore:"true"`
	Variables       map[string]string    `json:"-"`
	ServiceName     string               `json:"serviceName"`
	Agent           string               `json:"agent"`
	WorkingAgent    string               `json:"workingAgent"`
	workingAgentMu  sync.RWMutex         `json:"-"`
	Weight          string               `json:"weight"`
	IsStaging       bool                 `json:"isStaging"`
	TemplateMD5Prov string               `json:"templateMD5Prov"`
	TemplateMD5     string               `json:"templateMD5"`
	// Graphs: what the Graphs page draws of the proxy (GraphsOf), set by the API only
	Graphs *graphite.MonitorGraphs `json:"graphs,omitempty"`
	Lock   sync.Mutex
}

type DatabaseProxy interface {
	SetCluster(c Cluster)
	AddFlags(flags *pflag.FlagSet, conf *config.Config)
	Init()
	Refresh() error
	Failover()
	SetMaintenance(server Server)
	BackendsStateChange()
	GetType() string
	CertificatesReload() error
	IsRunning() bool
	IsIgnored() bool
	SetCredential(credential string)

	GetFailCount() int
	SetFailCount(c int)
	DelLock()
	SetLock()
	GetAgent() string
	GetName() string
	GetHost() string
	GetPort() string
	GetURL() string
	GetWritePort() int
	GetReadWritePort() int
	GetReadPort() int
	GetId() string
	GetState() string
	SetState(v string)
	GetUser() string
	GetPass() string
	GetServiceName() string
	GetOrchestrator() string

	GetPrevState() string

	SetPrevState(state string)
	GetCluster() Cluster
	GetClusterConnection() (*sqlx.DB, error)
	GetWorkingAgent() string
	SetWorkingAgent(agent string)
	GetWorkingOrchestratorNode() error

	IsFilterInTags(filter string) bool
	IsDown() bool
	GetProxyConfig() error
	GetJanitorWeight() string
	// GetInitContainer(collector opensvc.Collector) string
	GetVersion() string
	GetBindAddress() string
	GetBindAddressExtraIPV6() string
	GetUseSSL() string
	GetUseCompression() string
	GetDatadir() string
	GetConfigDatadir() string
	GetConfigConfigdir() string
	GetEnv() map[string]string
	GetSshEnv() string
	GetConfigProxyModule(variable string) string
	FetchStats()

	SetSuspect()

	SetID()
	SetDataDir()
	SetServiceName(namespace string)
	SetTemplateMD5(md5 string)
	SetStaging(staging bool)
	IsInStaging() bool

	SetProvisionCookie() error
	SetUnprovisionCookie() error
	SetReprovCookie() error
	SetRestartCookie() error
	SetWaitStartCookie() error
	SetWaitStopCookie() error
	SetConfigCookie() error
	SetConfigRefreshCookie() error
	SetNoConfigFetchCookie() error

	HasProvisionCookie() bool
	HasUnprovisionCookie() bool
	HasReprovCookie() bool
	HasRestartCookie() bool
	HasWaitStartCookie() bool
	HasWaitStopCookie() bool
	HasConfigCookie() bool
	HasConfigRefreshCookie() bool
	HasNoConfigFetchCookie() bool
	HasDNS() bool

	CheckNeedConfigFetch()

	DelProvisionCookie() error
	DelUnprovisionCookie() error
	DelReprovisionCookie() error
	DelRestartCookie() error
	DelWaitStartCookie() error
	DelWaitStopCookie() error
	DelConfigCookie() error
	DelConfigRefreshCookie() error
	DelNoConfigFetchCookie() error

	RotateProxyPasswords(password string)
}

type Backend struct {
	Host           string `json:"host"`
	Port           string `json:"port"`
	Status         string `json:"status"`
	Svname         string `json:"svname"`
	PrxName        string `json:"prxName"`
	PrxStatus      string `json:"prxStatus"`
	PrxConnections string `json:"prxConnections"`
	PrxHostgroup   string `json:"prxHostgroup"`
	PrxByteOut     string `json:"prxByteOut"`
	PrxByteIn      string `json:"prxByteIn"`
	PrxLatency     string `json:"prxLatency"`
	PrxMaintenance bool   `json:"prxMaintenance"`
}

// Base is the proxy's base, promoted to every kind, which embeds Proxy: what the code that only
// holds a DatabaseProxy reaches of the base (the tests).
func (proxy *Proxy) Base() *Proxy { return proxy }

// SidedBackend: one backend row of a proxy with its side, rw (a writer) or ro (a reader).
type SidedBackend struct {
	Side string
	Backend
}

// SidedBackends: the proxy's backend rows, writers then readers, the one walk of FetchStats (the
// proxy.* series) and IngestNetFromBackends (the network units).
func (proxy *Proxy) SidedBackends() []SidedBackend {
	out := make([]SidedBackend, 0, len(proxy.BackendsWrite)+len(proxy.BackendsRead))
	for _, b := range proxy.BackendsWrite {
		out = append(out, SidedBackend{"rw", b})
	}
	for _, b := range proxy.BackendsRead {
		out = append(out, SidedBackend{"ro", b})
	}
	return out
}

func (proxy *Proxy) FetchStats() {
	metrics := make([]graphite.Metric, 0)
	now := time.Now().Unix()
	for _, b := range proxy.SidedBackends() {
		// the backend as a graphite segment: rw-172-18-0-2-3306
		path := fmt.Sprintf("proxy.%s%s.%s-%s.", proxy.Type, proxy.Id, b.Side, graphite.Token(b.PrxName))
		metrics = append(metrics,
			graphite.NewMetric(path+"bytes_send", b.PrxByteOut, now),
			graphite.NewMetric(path+"bytes_received", b.PrxByteIn, now),
			graphite.NewMetric(path+"connections", b.PrxConnections, now),
			graphite.NewMetric(path+"latency", b.PrxLatency, now))
	}
	proxy.GetCluster().AddMetrics(metrics)
}

// GetWorkingOrchestratorNode sets the proxy's working agent to the node its backend runs its
// service on (RefreshProxyWorkingAgent): nothing on a backend that does not tell.
func (proxy *Proxy) GetWorkingOrchestratorNode() error {
	err := proxy.GetCluster().RefreshProxyWorkingAgent(proxy)
	if errors.Is(err, orchestrators.ErrOrchestratorNotSupported) {
		return nil
	}
	return err
}

// SetWorkingAgent sets the node the proxy's service runs on (RefreshProxyWorkingAgent).
func (proxy *Proxy) SetWorkingAgent(agent string) {
	proxy.workingAgentMu.Lock()
	proxy.WorkingAgent = agent
	proxy.workingAgentMu.Unlock()
}

// IngestNetFromBackends feeds the status fallback from the proxy's backend rows: the
// cumulative bytes in/out of every backend server the proxy reports (HAProxy stat bin/bout,
// ProxySQL BYTES_RECEIVED/BYTES_SENT). Counters are strings on the Backend view; anything
// unparsable counts as 0.
func (proxy *Proxy) IngestNetFromBackends() {
	if proxy == nil || proxy.ClusterGroup == nil {
		return
	}
	cluster := proxy.ClusterGroup
	var rx, tx uint64
	for _, b := range proxy.SidedBackends() {
		in, _ := strconv.ParseUint(strings.TrimSpace(b.PrxByteIn), 10, 64)
		out, _ := strconv.ParseUint(strings.TrimSpace(b.PrxByteOut), 10, 64)
		rx += in
		tx += out
	}
	if rx == 0 && tx == 0 {
		return
	}
	cluster.IngestProxyNetCounters(proxy.GetName(), time.Now(), rx, tx)
}

// proxyGraphs: what every proxy draws, from the backend rows it reports (FetchStats,
// proxy.<type><id>.<rw|ro>-<backend>.<key>): bytes to and from its backends are counters, the
// connections a level summed over the backends, the latency the worst backend's.
var proxyGraphs = []graphite.MonitorGraph{
	{Key: "bytes_send", Label: "Sent to backends", Chart: "Traffic", Unit: graphite.GraphUnitBytes, Counter: true},
	{Key: "bytes_received", Label: "Received from backends", Chart: "Traffic", Unit: graphite.GraphUnitBytes, Counter: true},
	{Key: "connections", Label: "Backend connections", Chart: "Connections", Unit: "connections", Aggregate: "sum"},
	{Key: "latency", Label: "Worst backend latency", Chart: "Latency", Unit: "as reported", Aggregate: "max"},
}

// GraphsOf: a proxy's graphs: its series under proxy.<type><id>, one per backend.
func (proxy *Proxy) GraphsOf() *graphite.MonitorGraphs {
	return &graphite.MonitorGraphs{Path: "proxy." + proxy.Type + proxy.Id + ".*", Metrics: proxyGraphs}
}

func (p *Proxy) GetOrchestrator() string {
	return p.GetCluster().GetConf().ProvOrchestrator
}

// GetInitContainer is the OpenSVC init container that fetches the proxy's configuration.
func (proxy *Proxy) GetInitContainer(collector opensvc.Collector) string {
	var vm string
	if collector.ProvMicroSrv == "docker" {
		vm = vm + `
[container#0002]
detach = false
type = docker
image = busybox
netns = container#01
start_timeout = 30s
rm = true
volume_mounts = /etc/localtime:/etc/localtime:ro {env.base_dir}/pod01:/data
command = sh -c 'wget -qO- http://{env.mrm_api_addr}/api/clusters/{env.mrm_cluster_name}/servers/{env.ip_pod01}/{env.port_pod01}/config|tar xzvf - -C /data'
optional=true

 `
	}
	return vm
}
