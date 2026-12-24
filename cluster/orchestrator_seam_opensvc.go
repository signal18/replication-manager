// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/credstore"
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	osvcbackend "github.com/signal18/replication-manager/plugins/orchestrators/opensvc"
	"github.com/signal18/replication-manager/share"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/state"
)

// The seam of the OpenSVC backend (plugins/orchestrators/opensvc Orchestrator, which implements
// the Service and the Namespace itself): the settings it reads, built from the cluster's
// configuration at each call, its logger and state hooks, the handles of the services it asks
// values of (they wrap *ServerMonitor, the proxies and *App and call the cluster's code), and the
// composition with the parts of the cluster's Orchestrator interface that take the cluster's own
// types (SERVICE_DESCRIPTION.md section 8).

// openSVCOrchestrator is the OpenSVC backend composed with its cluster-side part: the layouts,
// the keys of the namespace's secret (NamespaceSecrets) and the database backend's facts
// (DatabaseBackend), whose signatures carry the cluster's types.
type openSVCOrchestrator struct {
	*osvcbackend.Orchestrator
	openSVCUnsupported
	cluster *Cluster
}

// openSVCUnsupported answers, one level below the backend, the operations neither the backend
// nor the cluster-side part has (the upgrade script, a VM's status, the database tag defaults).
type openSVCUnsupported struct {
	*unsupportedOrchestrator
}

var _ Orchestrator = (*openSVCOrchestrator)(nil)

func newOpenSVCOrchestrator(cluster *Cluster, name string) *openSVCOrchestrator {
	o := &openSVCOrchestrator{cluster: cluster}
	o.openSVCUnsupported = openSVCUnsupported{&unsupportedOrchestrator{orch: o}}
	o.Orchestrator = osvcbackend.New(cluster.openSVCSeam(name, o.unsupported()))
	return o
}

func (u openSVCUnsupported) unsupported() *unsupportedOrchestrator { return u.unsupportedOrchestrator }

// openSVC is the OpenSVC backend of the cluster, for the cluster's code that calls it by its
// former names (the API, the tests): built on the spot, as the per-action functions did.
func (cluster *Cluster) openSVC() *osvcbackend.Orchestrator {
	return newOpenSVCOrchestrator(cluster, config.ConstOrchestratorOpenSVC).Orchestrator
}

// openSVCSeam is what the backend gets from the cluster.
func (cluster *Cluster) openSVCSeam(name string, unsupported osvcbackend.Fallback) osvcbackend.Seam {
	return osvcbackend.Seam{
		Name:     name,
		Settings: cluster.openSVCActionSettings,
		Connect:  cluster.OpenSVCConnect,
		Log:      cluster.openSVCLog,
		LogModule: func(module int, level string, format string, args ...interface{}) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, module, level, format, args...)
		},
		OpenState: func(code string) {
			cluster.SetState(code, state.State{ErrType: "WARNING", ErrDesc: clusterError[code], ErrFrom: "TOPO"})
		},
		SetVolumeRefusal: cluster.setVolumeResizeRefusal,
		NodesFailed: func(err error) {
			cluster.SetState("ERR00082", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00082"], err), ErrFrom: "TOPO"})
		},
		NodesAnswered: func(answered bool) { cluster.CanInitNodes = answered },
		Unsupported:   unsupported,
		Cluster: osvcbackend.ClusterSeam{
			ClusterName:   func() string { return cluster.Name },
			Namespace:     cluster.openSVCNamespace,
			SeedPasswords: cluster.seedOrchestratorPasswords,
			JobsKey:       cluster.GetJobsKey,
			SensorPrerequisites: func() *osvcbackend.SensorPrerequisites {
				if !cluster.Conf.MonitoringSystemResources {
					return nil
				}
				return &osvcbackend.SensorPrerequisites{
					Namespace: cluster.Name,
					APIKey:    cluster.GetSystemAPIKey(),
					ScriptKey: appJobScriptKey(),
					Script:    func() ([]byte, error) { return share.EmbededDbModuleFS.ReadFile("scripts/app_job.sh") },
				}
			},
			MonitorURL:   cluster.Conf.MonitorAPIURL,
			ReportSecret: cluster.reportOrchestratorSecret,
		},
		Database: func(d ServiceDescription) osvcbackend.DatabaseHandle {
			return openSVCDatabase{cluster, cluster.serviceOf(d).server}
		},
		Namespace: osvcbackend.NamespaceSeam{
			Store:              cluster.openSVCStoreOf,
			ServerStoreRefused: errServerStoreOrchestrator,
			Pools:              &cluster.opensvcPoolInfoCache,
			ComputeUnits:       cluster.openSVCComputeUnits,
		},
		Proxy: func(d ServiceDescription) osvcbackend.ProxyHandle { return openSVCProxy{cluster, cluster.serviceOf(d)} },
		App:   func(d ServiceDescription) osvcbackend.AppHandle { return openSVCApp{cluster, cluster.serviceOf(d).app} },
	}
}

// openSVCActionSettings are the keys the backend's actions read.
func (cluster *Cluster) openSVCActionSettings() osvcbackend.ActionSettings {
	conf := cluster.Conf
	return osvcbackend.ActionSettings{
		UseCollectorAPI:      conf.ProvOpensvcUseCollectorAPI,
		UseOrchestratedStart: conf.ProvOpensvcUseOrchestratedStart,
		V3ProvisionDelay:     conf.ProvOpensvcV3ProvisionDelay,
		SphinxAgents:         conf.ProvSphinxAgents,
		ClusterOrchestrator:  cluster.GetOrchestrator(),
		ProvType:             conf.ProvType,
		DBImage:              conf.ProvDbImg,
		DBDockerRunArgsLimit: conf.ProvDBDockerRunArgsLimit,
		Cores:                conf.ProvCores,
		Mem:                  conf.ProvMem,
		NetCNI:               conf.ProvNetCNI,
		OrchestratorCluster:  conf.ProvOrchestratorCluster,
		CollectorHost:        conf.ProvHost,
	}
}

// openSVCLog is the orchestrator module's logger, as the backend calls it.
func (cluster *Cluster) openSVCLog(level string, format string, args ...interface{}) {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, level, format, args...)
}

// openSVCBackend connects to the agent and returns the backend for one action.
func (cluster *Cluster) openSVCBackend() *osvcbackend.Backend {
	return cluster.openSVCBackendWith(cluster.OpenSVCConnect())
}

// openSVCBackendWith is the backend on a connection already made.
func (cluster *Cluster) openSVCBackendWith(svc opensvc.Collector) *osvcbackend.Backend {
	return cluster.openSVC().Backend(svc)
}

// The handles: a service as the backend asks for it.

// openSVCDatabase is a database server.
type openSVCDatabase struct {
	cluster *Cluster
	server  *ServerMonitor
}

func (h openSVCDatabase) Describe() ServiceDescription {
	return h.cluster.describeOpenSVCDatabase(h.server)
}
func (h openSVCDatabase) Identity() ServiceDescription {
	return h.cluster.describeServiceIdentity(h.server)
}
func (h openSVCDatabase) PlacementNode() string { return h.server.placementNode() }
func (h openSVCDatabase) AgentNames() []string  { return h.cluster.GetDatabaseAgentNames(h.server) }
func (h openSVCDatabase) ValidateRestartRid(rid string) error {
	return validateRestartRid(rid)
}

func (h openSVCDatabase) Index() (int, bool) {
	for i, srv := range h.cluster.Servers {
		if srv.Id == h.server.Id {
			return i, true
		}
	}
	return 0, false
}

func (h openSVCDatabase) SetWorkingAgent(running []string) string {
	server := h.server
	server.workingAgentMu.Lock()
	server.WorkingAgent = osvcbackend.WorkingAgent(running, server.Agent)
	server.workingAgentMu.Unlock()
	return server.GetWorkingAgent()
}

// openSVCProxy is a proxy (or the common part of one, whose working agent a read sets).
type openSVCProxy struct {
	cluster *Cluster
	ref     serviceRef
}

func (h openSVCProxy) Describe() ServiceDescription {
	return h.cluster.describeOpenSVCProxy(h.ref.proxy)
}
func (h openSVCProxy) Agent() string       { return h.ref.proxy.GetAgent() }
func (h openSVCProxy) WorkingName() string { return h.ref.workingProxy.GetName() }

func (h openSVCProxy) Index() (int, bool) {
	for i, srv := range h.cluster.Proxies {
		if srv.GetId() == h.ref.proxy.GetId() {
			return i, true
		}
	}
	return 0, false
}

func (h openSVCProxy) SetWorkingAgent(running []string) string {
	p := h.ref.workingProxy
	p.SetWorkingAgent(osvcbackend.WorkingAgent(running, p.GetAgent()))
	return p.GetWorkingAgent()
}

// openSVCApp is an app.
type openSVCApp struct {
	cluster *Cluster
	app     *App
}

func (h openSVCApp) Describe() ServiceDescription        { return h.cluster.describeOpenSVCApp(h.app) }
func (h openSVCApp) RefuseMonitorOnly() error            { return h.cluster.refuseMonitorOnlyApp(h.app) }
func (h openSVCApp) Agent() string                       { return h.app.GetAgent() }
func (h openSVCApp) Agents() string                      { return h.cluster.GetAppAgents(h.app.AppConfig) }
func (h openSVCApp) ServiceName() string                 { return h.app.GetServiceName() }
func (h openSVCApp) Started()                            { h.app.ArmOpenSVCPGCap() }
func (h openSVCApp) ValidateRestartRid(rid string) error { return ValidateAppRestartRid(rid) }
func (h openSVCApp) RefreshDefinition() error {
	return h.cluster.openSVC().UpdateAppTemplate(h)
}

func (h openSVCApp) Index() (int, bool) {
	for i, srv := range h.cluster.Apps {
		if srv.GetId() == h.app.GetId() {
			return i, true
		}
	}
	return 0, false
}

// The handles of the cluster's services, for the cluster's code that holds the service.
func (cluster *Cluster) openSVCDatabaseOf(server *ServerMonitor) openSVCDatabase {
	return openSVCDatabase{cluster, server}
}

func (cluster *Cluster) openSVCProxyOf(prx DatabaseProxy) openSVCProxy {
	return openSVCProxy{cluster, serviceRef{proxy: prx, workingProxy: prx}}
}

func (cluster *Cluster) openSVCAppOf(app *App) openSVCApp { return openSVCApp{cluster, app} }

// The names the API, the server package and the tests call: the backend's Service on the
// service's identity, or its agent lookups.

func (cluster *Cluster) OpenSVCStartDatabaseService(server *ServerMonitor) error {
	return cluster.openSVC().Start(cluster.describeServiceIdentity(server), "")
}

func (cluster *Cluster) OpenSVCStopDatabaseService(server *ServerMonitor) error {
	return cluster.openSVC().Stop(cluster.describeServiceIdentity(server), "")
}

func (cluster *Cluster) OpenSVCRestartDatabaseService(server *ServerMonitor, node string, rid string) error {
	return cluster.openSVC().RestartDatabase(cluster.openSVCDatabaseOf(server), node, rid)
}

func (cluster *Cluster) OpenSVCAbortDatabaseService(server *ServerMonitor) error {
	return cluster.openSVC().AbortRaw(cluster.describeServiceIdentity(server))
}

func (cluster *Cluster) OpenSVCClearDatabaseInstanceState(server *ServerMonitor, node string) error {
	return cluster.openSVC().ClearRaw(cluster.describeServiceIdentity(server), node)
}

func (cluster *Cluster) OpenSVCStartProxyService(server DatabaseProxy) error {
	return cluster.openSVC().Start(cluster.describeProxyIdentity(server), "")
}

func (cluster *Cluster) OpenSVCStopProxyService(server DatabaseProxy) error {
	return cluster.openSVC().Stop(cluster.describeProxyIdentity(server), "")
}

func (cluster *Cluster) OpenSVCAbortProxyService(server DatabaseProxy) error {
	return cluster.openSVC().AbortRaw(cluster.describeProxyIdentity(server))
}

func (cluster *Cluster) OpenSVCClearProxyInstanceState(server DatabaseProxy, node string) error {
	return cluster.openSVC().ClearRaw(cluster.describeProxyIdentity(server), node)
}

func (cluster *Cluster) OpenSVCStartAppService(app *App, node string) error {
	return cluster.openSVC().Start(cluster.describeAppIdentity(app), node)
}

func (cluster *Cluster) OpenSVCStopAppService(app *App, node string) error {
	return cluster.openSVC().Stop(cluster.describeAppIdentity(app), node)
}

func (cluster *Cluster) OpenSVCRestartAppService(app *App, node string, rid string) error {
	return cluster.openSVC().RestartApp(cluster.openSVCAppOf(app), node, rid)
}

func (cluster *Cluster) OpenSVCAbortAppService(app *App) error {
	return cluster.openSVC().AbortRaw(cluster.describeAppIdentity(app))
}

func (cluster *Cluster) OpenSVCClearAppInstanceState(app *App, node string) error {
	return cluster.openSVC().ClearRaw(cluster.describeAppIdentity(app), node)
}

func (cluster *Cluster) OpenSVCFoundDatabaseAgent(server *ServerMonitor) (opensvc.Host, error) {
	return cluster.openSVC().DatabaseAgent(cluster.openSVCDatabaseOf(server))
}

func (cluster *Cluster) FoundProxyAgent(proxy DatabaseProxy) (opensvc.Host, error) {
	return cluster.openSVC().ProxyAgent(cluster.openSVCProxyOf(proxy))
}

func (cluster *Cluster) OpenSVCFoundAppAgent(app *App) (opensvc.Host, error) {
	return cluster.openSVC().AppAgent(cluster.openSVCAppOf(app))
}

func (cluster *Cluster) FoundAllAppAgents(app *App) ([]opensvc.Host, error) {
	return cluster.openSVC().AllAppAgents(cluster.openSVCAppOf(app))
}

func (cluster *Cluster) OpenSVCGetNodes() ([]Agent, error) { return cluster.openSVC().Nodes() }

func (h openSVCDatabase) UnprovisionDescription() ServiceDescription {
	return h.cluster.describeOpenSVCUnprovision(h.server)
}

func (h openSVCDatabase) EngineApp() (osvcbackend.AppHandle, bool) {
	if app := h.cluster.engineAppOfServer(h.server); app != nil {
		return openSVCApp{h.cluster, app}, true
	}
	return nil, false
}

func (h openSVCApp) UnprovisionDescription() ServiceDescription {
	d := h.cluster.describeOpenSVCApp(h.app)
	d.App.Volumes = h.app.GetVolumes(true)
	return d
}

func (cluster *Cluster) OpenSVCUnprovisionAppService(app *App) error {
	return cluster.openSVC().Unprovision(cluster.describeAppIdentity(app))
}

// The cluster-side part of the composition: what takes or returns the cluster's own types.

func (o *openSVCOrchestrator) Layout(server *ServerMonitor) ServiceLayout {
	return o.cluster.databaseLayout(server)
}

func (o *openSVCOrchestrator) ProxyLayout(prx DatabaseProxy) ServiceLayout {
	return o.cluster.proxyLayout(prx)
}

// The provisioning's part of the handles.

func (h openSVCDatabase) Agent() string    { return h.server.Agent }
func (h openSVCDatabase) WarnRunAsVolume() { h.cluster.warnDBRunAsVolumeMismatch() }
func (h openSVCDatabase) ResolveImage()    { h.cluster.ResolveDatabaseImage(false) }
func (h openSVCDatabase) WaitStarted()     { h.cluster.WaitDatabaseStart(h.server) }
func (h openSVCDatabase) RenderV2() ([]byte, error) {
	return h.server.GenerateDBTemplateV2()
}
func (h openSVCDatabase) RenderV3() ([]byte, error) {
	return h.server.GenerateDBTemplateV3()
}
func (h openSVCDatabase) FailoverPlacement() bool { return h.cluster.dbFailoverPlacement() }

func (h openSVCDatabase) CollectorTemplate(svc opensvc.Collector, agent opensvc.Host, name string) (string, error) {
	s := h.server
	return s.GenerateDBTemplate(svc, []string{s.Host}, []string{s.Port}, []opensvc.Host{agent}, name, agent.Node_name)
}

func (h openSVCProxy) Name() string        { return h.ref.proxy.GetName() }
func (h openSVCProxy) ServiceName() string { return h.ref.proxy.GetServiceName() }
func (h openSVCProxy) Datadir() string     { return h.ref.proxy.GetDatadir() }
func (h openSVCProxy) SetTemplateMD5(md5 string) {
	h.ref.proxy.SetTemplateMD5(md5)
}
func (h openSVCProxy) RenderV2(servers string) ([]byte, error) {
	return h.cluster.OpenSVCGetProxyTemplateV2(servers, h.ref.proxy)
}
func (h openSVCProxy) RenderV3(servers string) ([]byte, error) {
	return h.cluster.OpenSVCGetProxyTemplateV3(servers, h.ref.proxy)
}

func (h openSVCProxy) ServerHosts() []string {
	srvlist := make([]string, len(h.cluster.Servers))
	for i, s := range h.cluster.Servers {
		srvlist[i] = s.Host
	}
	return srvlist
}

// Template is the proxy's own template (TemplatedProxy), as the backend provisions it.
func (h openSVCProxy) Template() (osvcbackend.ProxyTemplate, bool) {
	t, ok := h.ref.proxy.(TemplatedProxy)
	if !ok {
		return osvcbackend.ProxyTemplate{}, false
	}
	p := t.TemplateProvisioning()
	tmpl := osvcbackend.ProxyTemplate{
		ServiceName:              p.ServiceName,
		Placement:                osvcbackend.PlaceOnProxyAgents,
		PlacementGatesDefinition: p.PlacementGatesDefinition,
		DefinitionWithTemplate:   p.DefinitionWithTemplate,
		ServerSeparator:          p.ServerSeparator,
		Render:                   t.ServiceTemplate,
	}
	switch p.Placement {
	case PlaceOnDatabaseAgents:
		tmpl.Placement = osvcbackend.PlaceOnDatabaseAgents
	case PlaceOnSphinxAgents:
		tmpl.Placement = osvcbackend.PlaceOnSphinxAgents
	}
	if s, ok := h.ref.proxy.(SelfServingProxy); ok {
		tmpl.AlreadyServing = s.AlreadyServing
	}
	return tmpl, true
}

func (h openSVCApp) ProvisionDatabase() error { return h.cluster.ProvisionAppDatabase(h.app) }
func (h openSVCApp) RenewToken() error {
	_, err := h.cluster.RenewAppAPIToken(h.app)
	return err
}
func (h openSVCApp) ValidateVolumeSizes() error { return validateAppVolumeSizes(h.app) }
func (h openSVCApp) AdoptEngineCredential()     { h.cluster.adoptEngineAppCredential(h.app) }
func (h openSVCApp) Maps(agent string) osvcbackend.AppMaps {
	return h.cluster.openSVCAppMaps(agent, h.app)
}
func (h openSVCApp) RenderV2() ([]byte, error) { return h.cluster.OpenSVCGetAppTemplateV2(h.app) }
func (h openSVCApp) RenderV3() ([]byte, error) { return h.cluster.OpenSVCGetAppTemplateV3(h.app) }
func (h openSVCApp) Datadir() string           { return h.app.Datadir }
func (h openSVCApp) ProvisionRoutes() error    { return h.cluster.OpenSVCProvisionRoute(h.app) }

func (h openSVCApp) SetProvisionedMD5(md5 string) {
	h.app.TemplateMD5Prov = md5
	h.app.TemplateMD5 = h.app.TemplateMD5Prov
}

// Object is the app's description for the object its template was rendered for.
func (h openSVCApp) Object() ServiceDescription {
	d := h.cluster.describeOpenSVCApp(h.app)
	d.ServiceName, d.Placement.Agent = h.app.ServiceName, h.app.Agent
	return d
}

// Provision and Uprovision run the OpenSVC provision and unprovision of the server, one
// provisioning operation of the cluster at a time (#1769).
func (server *ServerMonitor) Uprovision() {
	cluster := server.ClusterGroup
	// one provisioning operation of the cluster at a time (#1769)
	cluster.provisioningMutex.Lock()
	defer cluster.provisioningMutex.Unlock()
	if err := cluster.openSVC().Unprovision(cluster.describeServiceIdentity(server)); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not unprovision database service %s: %s", server.ServiceName, err)
	}
}

func (server *ServerMonitor) Provision() {
	cluster := server.ClusterGroup
	// one provisioning operation of the cluster at a time (#1769); the result is returned now
	// (design 2.2): sent on the old shared channel with no reader, it blocked this goroutine
	cluster.provisioningMutex.Lock()
	defer cluster.provisioningMutex.Unlock()
	if err := cluster.openSVC().ProvisionDatabase(cluster.openSVCDatabaseOf(server)); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not provision database service %s: %s", server.ServiceName, err)
	}
}

// openSVCNamespace is the cluster's namespace as the backend creates it. The APU (Compute)
// sensor credential is the derived `system` API key, delivered through the OpenSVC secret
// (never svcenv nor git): app_job.sh logs in as `system` with it, so the stateless proxies and
// apps, which have no database password, can push /apu. Rotatable with the repman private key
// (GetSystemAPIKey = HMAC(SecretKey, cluster)).
func (cluster *Cluster) openSVCNamespace(agent string) osvcbackend.NamespaceDescription {
	return osvcbackend.NamespaceDescription{
		Name:           cluster.Name,
		Agent:          agent,
		AllowOverwrite: cluster.Conf.ProvObjectAllowOverwrite,
		Secrets:        []orchestrators.EnvVar{{Name: "SENSOR_API_KEY", Value: cluster.GetSystemAPIKey()}},
		Config: []orchestrators.EnvVar{
			{Name: "REPLICATION_MANAGER_USER", Value: "admin"},
			{Name: "REPLICATION_MANAGER_URL", Value: cluster.Conf.MonitorAPIURL()},
			{Name: "REPLICATION_MANAGER_CLUSTER_NAME", Value: cluster.GetClusterName()},
		},
	}
}

func (cluster *Cluster) OpenSVCProvisionDatabaseService(s *ServerMonitor) error {
	return cluster.openSVC().ProvisionDatabase(cluster.openSVCDatabaseOf(s))
}

func (cluster *Cluster) OpenSVCProvisionProxyService(pri DatabaseProxy) error {
	return cluster.openSVC().ProvisionProxy(cluster.openSVCProxyOf(pri))
}

func (cluster *Cluster) OpenSVCProvisionAppV3(app *App, svc opensvc.Collector, agent opensvc.Host) error {
	return cluster.openSVC().ProvisionAppV3(cluster.openSVCAppOf(app), svc, agent)
}

// OpenSVCCreateAppVariableMaps creates the app's sec and cfg objects and writes its keys.
func (cluster *Cluster) OpenSVCCreateAppVariableMaps(agent string, app *App) error {
	return cluster.openSVC().PushAppMaps(agent, cluster.openSVCAppOf(app))
}

// openSVCPublishJobsKey publishes the cluster's jobs key (GetJobsKey) as env/JOBS_API_KEY.
func (cluster *Cluster) openSVCPublishJobsKey(svc opensvc.Collector) error {
	return cluster.openSVC().PublishJobsKey(svc)
}

// The refresh, resize and cap part of the handles.

func (h openSVCDatabase) DeployImage() string { return h.cluster.deployImage() }
func (h openSVCDatabase) Galera() bool {
	return h.cluster.GetTopologyTarget() == config.TopoMultiMasterWsrep
}
func (h openSVCDatabase) OverrideImage(img string) func() {
	h.server.DeployImageOverride = img
	return func() { h.server.DeployImageOverride = "" }
}
func (h openSVCDatabase) RenderV3On(failover bool, nodes []string) ([]byte, error) {
	return h.server.generateDBTemplateV3(failover, nodes)
}

// CPUQuotaCores: the slice cap is the plan's contract (tier x cores per DBU), never below the
// technical cores (GetDBContainerCPUCapCores), in logical CPUs on the server's node (smt.go).
func (h openSVCDatabase) CPUQuotaCores() float64 {
	return h.cluster.cpuQuotaCoresOnNode(serverNode(h.server), h.cluster.GetDBContainerCPUCapCores())
}
func (h openSVCDatabase) DesiredPGCap() map[string]string {
	return h.cluster.openSVCDesiredPGCap(h.server)
}
func (h openSVCDatabase) IsDown() bool       { return h.server.IsDown() }
func (h openSVCDatabase) Heartbeats() int    { return int(h.cluster.StateMachine.GetHeartbeats()) }
func (h openSVCDatabase) ArmPGCap()          { h.server.ArmOpenSVCPGCap() }
func (h openSVCDatabase) PGCapPending() bool { return h.server.hasCookie(cookiePGCapPending) }
func (h openSVCDatabase) ClearPGCapPending() { h.server.delCookie(cookiePGCapPending) }
func (h openSVCDatabase) TryPGCap() bool {
	return atomic.CompareAndSwapInt32(&h.server.pgCapInFlight, 0, 1)
}
func (h openSVCDatabase) DonePGCap()             { atomic.StoreInt32(&h.server.pgCapInFlight, 0) }
func (h openSVCDatabase) JobsCreateTable() error { return h.server.JobsCreateTable() }
func (h openSVCDatabase) SetRestartCookie()      { h.server.SetRestartCookie() }
func (h openSVCDatabase) SetDiskReprovCookie()   { h.server.SetReprovCookieFor(ReprovReasonDiskSize) }
func (h openSVCDatabase) DeploymentReady()       { h.cluster.CheckDynamicResourceDeploymentReady() }
func (h openSVCDatabase) ClearDiskQuotaAbove()   { h.server.DiskQuotaAbove = nil }
func (h openSVCDatabase) SetDiskQuotaAbove(declaredGB int, volumeBytes int64) {
	h.server.DiskResizeRefused = nil
	h.server.DiskQuotaAbove = &DiskQuotaAbove{DeclaredGB: declaredGB, VolumeBytes: volumeBytes, Since: time.Now()}
}

func (h openSVCApp) Name() string       { return h.app.Name }
func (h openSVCApp) MapsDigest() string { return h.cluster.appMapsDigest(h.app) }
func (h openSVCApp) Sections() (osvcbackend.Sections, error) {
	return h.cluster.OpenSVCGetAppTemplateSectionMap(h.app)
}
func (h openSVCApp) SetTemplateMD5(md5 string)       { h.app.TemplateMD5 = md5 }
func (h openSVCApp) ReloadCommand() string           { return appReloadCommand(h.app) }
func (h openSVCApp) HasConfigurator() bool           { return h.app.ConfiguratorType() != "" }
func (h openSVCApp) InstanceNodes() ([]string, bool) { return appInstanceNodes(h.app) }
func (h openSVCApp) PGKeywords() map[string]string   { return h.cluster.appPGKeywords(h.app) }
func (h openSVCApp) DiskVolumes() []string           { return appDiskVolumes(h.app) }
func (h openSVCApp) PGCapPending() bool              { return h.app.hasCookie(appCookiePGCapPending) }
func (h openSVCApp) ClearPGCapPending()              { h.app.delCookie(appCookiePGCapPending) }
func (h openSVCApp) TryPGCap() bool                  { return h.app.pgCapInFlight.CompareAndSwap(false, true) }
func (h openSVCApp) DonePGCap()                      { h.app.pgCapInFlight.Store(false) }
func (h openSVCApp) PGCapFailed() int64              { return int64(h.app.pgCapAttempts.Add(1)) }
func (h openSVCApp) PGCapSucceeded()                 { h.app.pgCapAttempts.Store(0) }
func (h openSVCApp) SetLiveResizeError(msg string)   { h.app.setLiveResizeError(msg) }

// EngineScripts: the start script when the app has one, the configurator render when its
// monitor declares a configurator type (App.ConfiguratorType).
func (h openSVCApp) EngineScripts() []osvcbackend.EngineScript {
	var scripts []osvcbackend.EngineScript
	if script := appStartScript(h.app); script != "" {
		scripts = append(scripts, osvcbackend.EngineScript{Key: appStartScriptKey, Script: func() (string, error) { return script, nil }})
	}
	if h.app.ConfiguratorType() != "" {
		scripts = append(scripts, osvcbackend.EngineScript{Key: appConfiguratorScriptKey, Script: func() (string, error) {
			return h.cluster.AppConfiguratorScript(h.app)
		}})
	}
	return scripts
}

// The app's reload task and its errors, the backend's (the server package tests them).
const (
	appReloadCommandVariable = osvcbackend.ReloadCommandVariable
	appReloadTask            = osvcbackend.ReloadTask
)

var (
	// ErrAppNoReload: the app's template has no reload command (APP_RELOAD_COMMAND).
	ErrAppNoReload = osvcbackend.ErrNoReload
	// ErrAppNoReloadTask: the app's service was written before its template had a reload
	// command (update-opensvc-template or a reprovision adds its task#reload).
	ErrAppNoReloadTask = osvcbackend.ErrNoReloadTask
	// errAppDiskStaysAbove: a volume stays above the declared size (the orchestrator does not
	// shrink).
	errAppDiskStaysAbove = osvcbackend.ErrDiskStaysAbove
)

// The refresh names the API and the tests call.

func (cluster *Cluster) OpenSVCUpdateDatabaseTemplate(s *ServerMonitor) error {
	return cluster.openSVC().UpdateDatabaseTemplate(cluster.openSVCDatabaseOf(s))
}

func (cluster *Cluster) OpenSVCUpdateDatabaseServiceConfig(s *ServerMonitor, forcePull bool) error {
	return cluster.openSVC().SetPullPolicy(cluster.openSVCDatabaseOf(s), forcePull)
}

func (cluster *Cluster) OpenSVCUpdateAppTemplate(app *App) error {
	return cluster.openSVC().UpdateAppTemplate(cluster.openSVCAppOf(app))
}

func (cluster *Cluster) OpenSVCUpdateAppConfig(app *App) error {
	return cluster.openSVC().UpdateAppConfig(cluster.openSVCAppOf(app))
}

func (cluster *Cluster) OpenSVCPushAppVariableMaps(app *App) error {
	return cluster.openSVC().PushAppVariableMaps(cluster.openSVCAppOf(app))
}

func (cluster *Cluster) reloadAppConfiguration(app *App) error {
	return cluster.openSVC().ReloadAppConfiguration(cluster.openSVCAppOf(app))
}

// openSVCPoolCache is the cluster's pool list cache, kept by the backend.
type openSVCPoolCache = osvcbackend.PoolCache

// openSVCComputeUnits are the apps and proxies the compute sensor measures (the om3 pg metrics
// of their agents), and the ingest of a reading through IngestAppConsumedAPU (the same path the
// sidecar sensor pushed to). None when the cluster keeps no readings or does not monitor them.
func (cluster *Cluster) openSVCComputeUnits() ([]osvcbackend.ComputeUnit, func(u osvcbackend.ComputeUnit, start, end time.Time, memBytes int64, cores float64)) {
	if cluster.resources == nil || !cluster.Conf.MonitoringSystemResources {
		return nil, nil
	}
	type measured struct {
		kind ComputeKind
		name string
	}
	var of []measured
	units := make([]osvcbackend.ComputeUnit, 0, len(cluster.Apps)+len(cluster.Proxies))
	for _, app := range cluster.Apps {
		if app == nil || app.ServiceName == "" || app.IsDown() {
			continue
		}
		agents := make([]string, 0, 3)
		for _, a := range strings.Split(cluster.GetAppAgents(app.AppConfig), ",") {
			if a = strings.TrimSpace(a); a != "" {
				agents = append(agents, a)
			}
		}
		units = append(units, osvcbackend.ComputeUnit{ID: len(of), Path: app.ServiceName, Agents: agents})
		of = append(of, measured{KindApp, app.Name})
	}
	for _, prx := range cluster.Proxies {
		if prx == nil || prx.IsDown() || prx.GetAgent() == "" {
			continue
		}
		units = append(units, osvcbackend.ComputeUnit{ID: len(of), Path: cluster.Name + "/svc/" + prx.GetName(), Agents: []string{prx.GetAgent()}})
		of = append(of, measured{KindProxy, prx.GetName()})
	}
	return units, func(u osvcbackend.ComputeUnit, start, end time.Time, memBytes int64, cores float64) {
		cluster.IngestAppConsumedAPU(of[u.ID].kind, of[u.ID].name, start, end, memBytes, cores, 0)
	}
}

// The routes' part of the app handle.
func (h openSVCApp) WithdrawRoutes() error { return h.cluster.withdrawGatewayRoutes(h.app) }
func (h openSVCApp) ManagedCNAME(cname string) bool {
	_, managed := h.cluster.ManagedHostCNAME(cname)
	return managed
}
func (h openSVCApp) DeprovisionDNS(cname string) error { return h.cluster.BashScriptDeprovDNS(cname) }

func (cluster *Cluster) GetGottyServer(srv string, rid string, agent string) (string, string, string) {
	return cluster.openSVC().Terminal(srv, rid, agent)
}

func (cluster *Cluster) OpenSVCGetPoolInfoList() ([]opensvc.PoolInfo, error) {
	return cluster.openSVC().PoolList(osvcbackend.PoolCacheTTL, false)
}

func (cluster *Cluster) OpenSVCGetPoolInfoListFresh() ([]opensvc.PoolInfo, error) {
	return cluster.openSVC().PoolList(osvcbackend.PoolCacheTTL, true)
}

// The cluster-side keys of the namespace's secret (NamespaceSecrets).

// InitCredentials: the init containers' admin login (seedOrchestratorPasswords) and the jobs key.
func (o *openSVCOrchestrator) InitCredentials() []initCredential {
	return []initCredential{
		{key: "REPLICATION_MANAGER_PASSWORD", value: o.cluster.GetAPIUsers()["admin"].Password, onlyIfPresent: true},
		o.cluster.jobsKeyCredential(),
	}
}

// FollowAdminPassword queues the admin password to REPLICATION_MANAGER_PASSWORD of the env secret.
func (o *openSVCOrchestrator) FollowAdminPassword(password string) error {
	o.cluster.queueOrchestrator("REPLICATION_MANAGER_PASSWORD", password)
	return nil
}

// WriteClusterConfigKey writes the key in the cluster's env config object, through the cluster
// API (v3 or v2); the collector API has none.
func (o *openSVCOrchestrator) WriteClusterConfigKey(key string, value string) error {
	if o.cluster.Conf.ProvOpensvcUseCollectorAPI {
		return errBootstrapDRNoClusterKey
	}
	return o.Orchestrator.WriteEnvConfigKey(key, value)
}

// CheckDatabaseSecret is the WARN0275 check of the env secret's MYSQL_ROOT_PASSWORD.
func (o *openSVCOrchestrator) CheckDatabaseSecret() error {
	o.cluster.checkOpenSVCRootPassword()
	return nil
}

func (o *openSVCOrchestrator) RotateDatabasePassword(password string) error {
	return o.cluster.writeOpenSVCRootPassword(o.cluster.OpenSVCConnect(), password)
}

// DatabaseResizer is the live pg update of the container cgroup.
func (o *openSVCOrchestrator) DatabaseResizer() (ResourceResizer, error) {
	return openSVCResizer{o.cluster}, nil
}

// RunsJobsContainer: the jobs container of a docker or podman service.
func (o *openSVCOrchestrator) RunsJobsContainer() bool {
	return o.cluster.Conf.ProvType == "docker" || o.cluster.Conf.ProvType == "podman"
}

func (cluster *Cluster) GetDatabaseServiceConfig(s *ServerMonitor) []byte {
	return cluster.openSVC().ServiceConfig(cluster.openSVCDatabaseOf(s))
}

// The renders, the settings, the descriptions, the connection, the secret store and the
// cluster-side state of the OpenSVC backend (the pg cap arming, the root password check).

// The Service of the OpenSVC backend: each method resolves the description to its service
// (serviceOf) and calls what the per-kind method of the same action called.

// openSVCSettings are the settings the OpenSVC backend reads, copied from the configuration.
func (cluster *Cluster) openSVCSettings() osvcbackend.Settings {
	conf := cluster.Conf
	return osvcbackend.Settings{
		ProvType:            conf.ProvType,
		DiskType:            conf.ProvDiskType,
		DiskPool:            conf.ProvDiskPool,
		DiskFS:              conf.ProvDiskFS,
		DiskDevice:          conf.ProvDiskDevice,
		DiskFSCompress:      conf.ProvDiskFSCompress,
		DiskDockerSize:      conf.ProvDiskDockerSize,
		VolumeDocker:        conf.ProvVolumeDocker,
		DockerDaemonPrivate: conf.ProvDockerDaemonPrivate,
		NetCNI:              conf.ProvNetCNI,
		NetCNICluster:       conf.ProvNetCNICluster,
		NetIface:            conf.ProvNetIface,
		NetDockerRunArgs:    conf.ProvNetDockerRunArgs,
		CodeApp:             conf.ProvCodeApp,
		DBDockerRunArgs:     conf.ProvDBDockerRunArgs,
		DBJobsDockerRunArgs: conf.ProvDBJobsDockerRunArgs,
		DBTmpfsSize:         conf.ProvDBDockerTmpfsSize,
	}
}

// GenerateDBTemplateMap is the server's service definition as sections (the v2 and v3 parts).
func (server *ServerMonitor) GenerateDBTemplateMap() map[string]map[string]string {
	cluster := server.ClusterGroup
	return osvcbackend.DatabaseSections(cluster.openSVCSettings(), cluster.describeDatabase(server, false, nil))
}

func (server *ServerMonitor) GenerateDBTemplateV2() ([]byte, error) {
	cluster := server.ClusterGroup
	return osvcbackend.DatabaseTemplateV2(cluster.openSVCSettings(), cluster.describeDatabase(server, false, nil))
}

func (server *ServerMonitor) GenerateDBTemplateV3() ([]byte, error) {
	return server.generateDBTemplateV3(server.ClusterGroup.dbFailoverPlacement(), nil)
}

// generateDBTemplateV3 renders the service, placed for failover (#2004) or pinned to the
// server's agent. A failover service on nodes (its live node list) keeps them; nil places
// it on the server's agents.
func (server *ServerMonitor) generateDBTemplateV3(failover bool, nodes []string) ([]byte, error) {
	cluster := server.ClusterGroup
	return osvcbackend.DatabaseTemplateV3(cluster.openSVCSettings(), cluster.describeDatabase(server, failover, nodes), cluster.openSVCLog)
}

// The OpenSVC sections the proxy and app definitions still build in the cluster package, from
// the backend's translation of them (the same settings).

func (cluster *Cluster) OpenSVCGetNetSection() map[string]string {
	return osvcbackend.NetSection(cluster.openSVCSettings())
}

func (cluster *Cluster) OpenSVCGetNamespaceContainerSection(startTimeout string) map[string]string {
	return osvcbackend.NamespaceContainerSection(cluster.openSVCSettings(), startTimeout)
}

func (cluster *Cluster) OpenSVCGetInitContainerSection(port string) map[string]string {
	return osvcbackend.InitContainerSection(cluster.openSVCSettings(), port, cluster.bootstrapDRURLMapped())
}

func (cluster *Cluster) openSVCGetEnginesBundleContainerSection(engines []string, image string) map[string]string {
	if len(engines) == 0 {
		return map[string]string{}
	}
	command, err := cluster.enginesBundleCommand(engines)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "%s; the engines bundle is not rendered", err)
		return map[string]string{}
	}
	return osvcbackend.EnginesBundleContainerSection(cluster.openSVCSettings(), engines, command, image, cluster.Conf.ProvOpensvcImageForcePull)
}

func openSVCAddEnginesBundleToDBContainer(svccontainer map[string]string, engines []string) {
	osvcbackend.AddEnginesBundleToDBContainer(svccontainer, engines)
}

func openSVCServiceCgroupMount(namespace, svcname string) string {
	return osvcbackend.ServiceCgroupMount(namespace, svcname)
}

func placeServiceForFailover(svcsection map[string]map[string]string, nodes []string, movingVolume bool) {
	osvcbackend.PlaceServiceForFailover(svcsection, nodes, movingVolume)
}

func OpenSVCCPUQuotaKeyword(cores float64) string { return osvcbackend.CPUQuotaKeyword(cores) }

func startTimeoutOrDefault(v string) string { return osvcbackend.StartTimeoutOrDefault(v) }

const (
	openSVCPriorityDatabase = osvcbackend.PriorityDatabase
	openSVCPriorityProxy    = osvcbackend.PriorityProxy
	bootstrapInitCommand    = osvcbackend.BootstrapInitCommand
)

func (cluster *Cluster) OpenSVCGetFSDockerPrivateSection() map[string]string {
	return osvcbackend.FSDockerPrivateSection(cluster.openSVCSettings())
}

func (cluster *Cluster) OpenSVCGetDiskLoopbackDockerPrivateSection() map[string]string {
	return osvcbackend.DiskLoopbackDockerPrivateSection(cluster.openSVCSettings())
}

func (cluster *Cluster) OpenSVCGetDiskZpoolDockerPrivateSection() map[string]string {
	return osvcbackend.DiskZpoolDockerPrivateSection(cluster.openSVCSettings())
}

func (cluster *Cluster) OpenSVCGetDiskLoopbackPodSection() map[string]string {
	return osvcbackend.DiskLoopbackPodSection(cluster.openSVCSettings())
}

func (cluster *Cluster) OpenSVCGetDiskLoopbackSnapshotPodSection() map[string]string {
	return osvcbackend.DiskLoopbackSnapshotPodSection(cluster.openSVCSettings())
}

func (cluster *Cluster) OpenSVCGetFSPodSection() map[string]string {
	return osvcbackend.FSPodSection(cluster.openSVCSettings())
}

func (cluster *Cluster) OpenSVCGetVolumeDockerSection() map[string]string {
	return osvcbackend.VolumeDockerSection(cluster.openSVCSettings())
}

// openSVCProxySettings are the proxy services' settings the OpenSVC backend reads. The VIP of
// the env section is filled from ext-proxy-vip when prov-proxy-route-addr is unset, as before.
func (cluster *Cluster) openSVCProxySettings() osvcbackend.ProxySettings {
	conf := cluster.Conf
	if conf.ExtProxyVIP != "" && conf.ProvProxRouteAddr == "" {
		conf.ProvProxRouteAddr, conf.ProvProxRoutePort = misc.SplitHostPort(conf.ExtProxyVIP)
	}
	return osvcbackend.ProxySettings{
		ProvType:          conf.ProvProxType,
		DiskType:          conf.ProvProxDiskType,
		DiskPool:          conf.ProvProxDiskPool,
		VolumeData:        conf.ProvProxVolumeData,
		DockerRunArgs:     conf.ProvProxDockerRunArgs,
		Gateway:           conf.ProvProxGateway,
		Netmask:           conf.ProvProxNetmask,
		SphinxImg:         conf.ProvSphinxImg,
		SphinxMem:         conf.ProvSphinxMem,
		SphinxMaxChildren: conf.ProvSphinxMaxChildren,
		HaproxyImg:        conf.ProvProxHaproxyImg,
		ProxysqlImg:       cluster.ProxysqlImage(),
		MaxscaleImg:       conf.ProvProxMaxscaleImg,
		ShardproxyImg:     conf.ProvProxShardingImg,
		MaxinfoPort:       conf.MxsMaxinfoPort,
		BinlogPort:        conf.MxsBinlogPort,
		VIPAddr:           conf.ProvProxRouteAddr,
		VIPPort:           conf.ProvProxRoutePort,
		VIPNetmask:        conf.ProvProxRouteMask,
		APIAddr:           conf.MonitorAddress + ":" + conf.HttpPort,
		ClusterName:       cluster.GetClusterName(),
	}
}

// OpenSVCGetProxyTemplateSectionMap is the proxy's service definition as sections.
func (cluster *Cluster) OpenSVCGetProxyTemplateSectionMap(servers string, pri DatabaseProxy) map[string]map[string]string {
	return osvcbackend.ProxySections(cluster.openSVCSettings(), cluster.openSVCProxySettings(), cluster.describeProxy(pri, servers))
}

func (cluster *Cluster) OpenSVCGetProxyTemplateV2(servers string, pri DatabaseProxy) ([]byte, error) {
	return osvcbackend.ProxyTemplateV2(cluster.openSVCSettings(), cluster.openSVCProxySettings(), cluster.describeProxy(pri, servers))
}

// OpenSVCGetProxyTemplateV3 is the proxy's v3 definition; the cluster's only proxy is placed for
// failover (#2289), its pool lookup having a deadline on v3.
func (cluster *Cluster) OpenSVCGetProxyTemplateV3(servers string, pri DatabaseProxy) ([]byte, error) {
	d := cluster.describeProxy(pri, servers)
	var pools []osvcbackend.PoolInfo
	var poolsErr error
	if d.Proxy.SingleFailover {
		var list []opensvc.PoolInfo
		list, poolsErr = cluster.OpenSVCGetPoolInfoList()
		pools = openSVCPools(list)
	}
	return osvcbackend.ProxyTemplateV3(cluster.openSVCSettings(), cluster.openSVCProxySettings(), d, pools, poolsErr, cluster.openSVCLog)
}

// openSVCPools is the client's pool list as the backend reads it.
func openSVCPools(list []opensvc.PoolInfo) []osvcbackend.PoolInfo {
	if list == nil {
		return nil
	}
	pools := make([]osvcbackend.PoolInfo, len(list))
	for i, p := range list {
		pools[i] = osvcbackend.PoolInfo{Name: p.Name, Shared: p.Shared, Capabilities: p.Capabilities}
	}
	return pools
}

// OpenSVCGetProxyDefaultSection is the DEFAULT section of the proxy's OpenSVC service.
func (cluster *Cluster) OpenSVCGetProxyDefaultSection(server DatabaseProxy) map[string]string {
	legacy := ""
	if cluster.Conf.ProvProxDiskPool == "zpool" && cluster.Conf.ProvProxAgentsFailover != "" {
		legacy = cluster.Conf.ProvProxAgentsFailover
	}
	return osvcbackend.ProxyDefaultSection(cluster.openSVCSettings(), cluster.openSVCProxySettings(), server.GetAgent(), legacy)
}

func (cluster *Cluster) OpenSVCGetSensorContainerSection(kind string, name string) map[string]string {
	return osvcbackend.SensorContainerSection(cluster.openSVCSettings(), kind, name, cluster.Name, cluster.sensorStartTimeout(kind))
}

// openSVCAppLog is the app module's logger, as the backend calls it.
func (cluster *Cluster) openSVCAppLog(level string, format string, args ...interface{}) {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, level, format, args...)
}

// OpenSVCGetAppTemplateSectionMap renders the app's service definition. A refusal is kept
// on the app (APPERR012, an ERROR state in the app's view) until a rendering succeeds: the
// provisioning and the definition refresh stop on it, the running containers stay.
func (cluster *Cluster) OpenSVCGetAppTemplateSectionMap(app *App) (map[string]map[string]string, error) {
	svcsection, err := cluster.openSVCAppTemplateSectionMap(app)
	if err != nil {
		app.setServiceDefinitionError(err.Error())
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlErr, "App %s: service definition refused: %s", app.Name, err)
		return nil, err
	}
	app.setServiceDefinitionError("")
	return svcsection, nil
}

func (cluster *Cluster) openSVCAppTemplateSectionMap(app *App) (map[string]map[string]string, error) {
	if app.AppConfig.ProvAppDockerImg == "" {
		return nil, errors.New("App image is not defined in app config")
	}
	if err := cluster.validateAppDeploymentForService(app); err != nil {
		return nil, fmt.Errorf("app %s: %w", app.Name, err)
	}
	d := cluster.describeApp(app)
	var pools []osvcbackend.PoolInfo
	if len(app.AppConfig.Deployment.Storages.Volumes) > 0 {
		list, err := cluster.OpenSVCGetPoolInfoListFresh()
		d.App.PoolsErr = err
		pools = openSVCPools(list)
	}
	return osvcbackend.AppSections(cluster.openSVCSettings(), d, pools, cluster.openSVCAppLog, cluster.openSVCLog)
}

func (cluster *Cluster) OpenSVCGetAppTemplateV2(app *App) ([]byte, error) {
	svcsection, err := cluster.OpenSVCGetAppTemplateSectionMap(app)
	if err != nil {
		return []byte(""), err
	}
	return osvcbackend.JSONBytes(svcsection)
}

func (cluster *Cluster) OpenSVCGetAppTemplateV3(app *App) ([]byte, error) {
	svcsection, err := cluster.OpenSVCGetAppTemplateSectionMap(app)
	if err != nil {
		return nil, err
	}
	return osvcbackend.IniBytes(svcsection)
}

const appImageReference = osvcbackend.AppImageReference

// The lifecycle actions of the OpenSVC backend (plugins/orchestrators/opensvc Backend), as the
// cluster calls them: one connection per action, the settings the actions read, the descriptions
// of the services, their handles.

// describeOpenSVCDatabase is a database server's identity, the agents it may be placed on, and on
// a Galera cluster the bootstrap option and the name wait of its next start.
func (cluster *Cluster) describeOpenSVCDatabase(server *ServerMonitor) ServiceDescription {
	d := cluster.describeServiceIdentity(server)
	d.Placement.Agents = cluster.GetDatabaseAgentNames(server)
	if cluster.GetTopologyTarget() == config.TopoMultiMasterWsrep {
		d.Database.Galera = true
		d.Database.GaleraBootstrap = cluster.isGaleraBootstrapNode(server)
		d.Database.GaleraNameWait = galeraNameWaitCommand(server.Host, server.ServiceName)
	}
	return d
}

// describeOpenSVCUnprovision is a database server's identity and its ColumnStore volume (the
// columnstore topology, or the mcs tag with the engines bundle: HasColumnstore, the same rule as
// the volume's rendering, #2007).
func (cluster *Cluster) describeOpenSVCUnprovision(server *ServerMonitor) ServiceDescription {
	d := cluster.describeServiceIdentity(server)
	d.Database.Columnstore = cluster.HasColumnstore()
	return d
}

// describeOpenSVCProxy is a proxy's identity.
func (cluster *Cluster) describeOpenSVCProxy(prx DatabaseProxy) ServiceDescription {
	d := cluster.describeProxyIdentity(prx)
	if prx != nil {
		d.ID = prx.GetId()
	}
	return d
}

// describeOpenSVCApp is an app's identity and its configuration.
func (cluster *Cluster) describeOpenSVCApp(app *App) ServiceDescription {
	return ServiceDescription{
		Kind:        orchestrators.KindApp,
		Namespace:   cluster.Name,
		ID:          app.GetId(),
		Name:        app.Name,
		ServiceName: app.GetServiceName(),
		Host:        app.Host,
		Placement:   orchestrators.Placement{Agent: app.GetAgent(), Node: app.GetAgent()},
		App:         &orchestrators.AppService{Config: app.GetAppConfig()},
	}
}

// ErrOpenSVCAbortNotSupported and ErrOpenSVCClearNotSupported are the backend's refusals of an
// abort and a clear on an API version without them (the server package tests them).
var (
	ErrOpenSVCAbortNotSupported = osvcbackend.ErrAbortNotSupported
	ErrOpenSVCClearNotSupported = osvcbackend.ErrClearNotSupported
)

func (cluster *Cluster) OpenSVCConnect() opensvc.Collector {
	return osvcbackend.Connect(cluster.openSVCConnSettings(), cluster.openSVCConnHooks())
}

// openSVCConnSettings are the keys the OpenSVC agent client is built from.
func (cluster *Cluster) openSVCConnSettings() osvcbackend.ConnSettings {
	conf := cluster.Conf
	s := osvcbackend.ConnSettings{
		UseCollectorAPI:    conf.ProvOpensvcUseCollectorAPI,
		P12Path:            conf.ProvOpensvcP12Certificate,
		PemDir:             filepath.Join(conf.WorkingDir, ".opensvc-pem"),
		EventTimeoutSecond: conf.ProvEventTimeout,
		Verbose:            cluster.GetLogLevel(),
	}
	if !conf.ProvOpensvcUseCollectorAPI {
		s.P12Secret = conf.GetDecryptedValue("opensvc-p12-secret")
	}
	s.Host, s.Port = misc.SplitHostPort(conf.ProvHost)
	s.User, s.Pass = misc.SplitPair(conf.ProvAdminUser)
	s.RplMgrUser, s.RplMgrPassword = misc.SplitPair(conf.ProvUser)
	s.RplMgrCodeApp = conf.ProvCodeApp
	s.ProvAgents = conf.ProvAgents
	provMemMB, _ := config.ParseUnitMeasurementToInt("M,bytes,required", conf.ProvMem, true)
	s.ProvMem = strconv.Itoa(provMemMB)
	s.ProvPwd = cluster.GetDbPass()
	s.ProvIops = conf.ProvIops
	s.ProvCores = conf.ProvCores
	s.ProvTags = conf.ProvTags
	s.ProvDisk = conf.ProvDisk
	s.ProvNetMask = conf.ProvNetmask
	s.ProvNetGateway = conf.ProvGateway
	s.ProvNetIface = conf.ProvNetIface
	s.ProvMicroSrv = conf.ProvType
	s.ProvFSType = conf.ProvDiskFS
	s.ProvFSPool = conf.ProvDiskPool
	s.ProvFSMode = conf.ProvDiskType
	s.ProvFSPath = conf.ProvDiskDevice
	s.ProvDockerImg = conf.ProvDbImg
	s.ProvProxAgents = conf.ProvProxAgents
	s.ProvProxDisk = conf.ProvProxDisk
	s.ProvProxNetMask = conf.ProvProxNetmask
	s.ProvProxNetGateway = conf.ProvProxGateway
	s.ProvProxNetIface = conf.ProvProxNetIface
	s.ProvProxMicroSrv = conf.ProvProxType
	s.ProvProxFSType = conf.ProvProxDiskFS
	s.ProvProxFSPool = conf.ProvProxDiskPool
	s.ProvProxFSMode = conf.ProvProxDiskType
	s.ProvProxFSPath = conf.ProvProxDiskDevice
	s.ProvProxDockerMaxscaleImg = conf.ProvProxMaxscaleImg
	s.ProvProxDockerHaproxyImg = conf.ProvProxHaproxyImg
	s.ProvProxDockerProxysqlImg = cluster.ProxysqlImage()
	s.ProvProxDockerShardproxyImg = conf.ProvProxShardingImg
	s.ProvNetCNI = conf.ProvNetCNI
	s.ProvProxTags = conf.ProvProxTags
	return s
}

// openSVCConnHooks are the cluster's side of the connection: its verbosity and log, the
// certificate state and its WARN0099, the API version detected.
func (cluster *Cluster) openSVCConnHooks() osvcbackend.ConnHooks {
	conf := cluster.Conf
	return osvcbackend.ConnHooks{
		Loggable:    conf.IsEligibleForPrinting,
		Logrus:      cluster.Logrus,
		MessageChan: cluster.MessageChan,
		Log:         cluster.openSVCLog,
		Cert:        &cluster.openSVCCert,
		CertFailed: func(loadErr error) {
			cluster.SetState("WARN0099", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0099"], conf.ProvOpensvcP12Certificate, loadErr), ErrFrom: "OpenSVC"})
		},
		Version:     cluster.GetOrchestratorVersion,
		ShouldProbe: cluster.ShouldProbeOrchestratorVersion,
		SetVersion:  cluster.SetOrchestratorVersion,
	}
}

// openSVCCertState is the cluster's view of its OpenSVC client certificate, kept by the backend
// (plugins/orchestrators/opensvc CertState, recorded at each connection).
type openSVCCertState = osvcbackend.CertState

// AppRestartAllNodes: no node, ALL or * restarts every instance.
func AppRestartAllNodes(node string) bool { return osvcbackend.AllNodes(node) }

// The backend's names the cluster package's OpenSVC code not moved yet still uses.
var (
	isOpenSVCAlreadyExists           = osvcbackend.IsAlreadyExists
	normalizeOpenSVCV3ProvisionDelay = osvcbackend.NormalizeV3ProvisionDelay
	isOrchestrationInProgress        = osvcbackend.IsOrchestrationInProgress
	templateForLog                   = osvcbackend.TemplateForLog
	openSVCConfigValue               = osvcbackend.ConfigValue
)

const (
	openSVCConfigSettleTimeout = osvcbackend.ConfigSettleTimeout
	orchestrationSettleTimeout = osvcbackend.OrchestrationSettleTimeout
	galeraNameWaitMark         = osvcbackend.GaleraNameWaitMark
)

// errOpenSVCCertNotLoaded is the secret sink's refusal when the cluster's p12 could not be loaded.
var errOpenSVCCertNotLoaded = osvcbackend.ErrCertNotLoaded

// openSVCStore is an OpenSVC sec object as a write-only copy sink (the backend's Store).
type openSVCStore = osvcbackend.Store

// openSVCStore is the cluster's env secret.
func (cluster *Cluster) openSVCStore() *openSVCStore {
	return cluster.openSVCStoreOf(cluster.Name, orchestratorEnvObject)
}

// openSVCStoreOf is the sec object namespace/object reached through the cluster's agent.
func (cluster *Cluster) openSVCStoreOf(namespace, object string) *openSVCStore {
	return &osvcbackend.Store{
		Namespace:     namespace,
		Object:        object,
		Connect:       cluster.OpenSVCConnect,
		CertNotLoaded: func() bool { return !cluster.Conf.ProvOpensvcUseCollectorAPI && cluster.openSVCCertFailed() },
		Timeout:       cluster.storeTimeout,
		Log:           cluster.openSVCLog,
	}
}

// volumeResizeRefusal is a volume object whose grow to its pushed definition's size the
// orchestrator refused (the backend's VolumeRefusal), kept by the cluster as WARN0384.
type volumeResizeRefusal = osvcbackend.VolumeRefusal

// errOpenSVCNoNodes: the agent answered with no node.
var errOpenSVCNoNodes = osvcbackend.ErrNoNodes

// The app's variable maps on the agent (the backend's PushAppMaps): the keys the common code
// resolves (app_maps.go), written in the app's sec and cfg objects.

// openSVCAppMaps are the app's maps as the backend writes them.
func (cluster *Cluster) openSVCAppMaps(agent string, app *App) osvcbackend.AppMaps {
	conv := func(keys []appMapKey) []osvcbackend.MapKey {
		out := make([]osvcbackend.MapKey, 0, len(keys))
		for _, k := range keys {
			out = append(out, osvcbackend.MapKey{Secret: k.secret, Name: k.name, Value: k.value, Conditional: k.conditional, Bare: k.bare})
		}
		return out
	}
	m := cluster.appVariableMaps(app)
	maps := osvcbackend.AppMaps{
		Namespace:    cluster.Name,
		Object:       app.Name,
		Agent:        agent,
		Variables:    app.AppConfig.Deployment.Variables,
		VariableKeys: conv(m.variables),
	}
	for _, group := range m.then {
		maps.Then = append(maps.Then, func() ([]osvcbackend.MapKey, error) {
			keys, err := group()
			return conv(keys), err
		})
	}
	return maps
}

// The app's live cap and reload on the agent: the pg update after a start, the live resize of
// its cap, the reload of its configuration, the read of the cap in force.

// appCookiePGCapPending: the app was (re)started with its cap on the om3 slice, which om3
// applies on a pg update only (project notes: nothing applies it at start); the next
// refresh that sees the app running runs it, as ArmOpenSVCPGCap does for a database server.
const appCookiePGCapPending = "pgcap"

// ArmOpenSVCPGCap marks the app for a pg update once it runs (no-op when its cap is a
// docker limit or outside OpenSVC v3).
func (app *App) ArmOpenSVCPGCap() {
	cluster := app.ClusterGroup
	if cluster == nil || cluster.GetOrchestrator() != config.ConstOrchestratorOpenSVC || cluster.Conf.ProvOpensvcUseCollectorAPI || !cluster.appCapOnSlice(app) {
		return
	}
	app.createCookie(appCookiePGCapPending)
}

// errAppCapNotRead: the cap in force of the app's service could not be read from its definition.
var errAppCapNotRead = osvcbackend.ErrAppCapNotRead

// The routes of an app on the gateway (app_route.go): the fragments built and published by the
// backend, a leftover of the OpenSVC backend until the routes are common code.

// ErrSlice is the failures of the merge task on the gateway's nodes, one per line.
type ErrSlice = osvcbackend.ErrSlice

var (
	normalizeRouteCNAME           = osvcbackend.NormalizeRouteCNAME
	buildRouteFragment            = osvcbackend.BuildRouteFragment
	buildGroupedHostRouteFragment = osvcbackend.BuildGroupedHostRouteFragment
)

// openSVCAppDNSName is the name the gateway reaches the app's instances by.
func (cluster *Cluster) openSVCAppDNSName(app *App) string {
	return osvcbackend.AppDNSName(app.Name, cluster.Name, cluster.Conf.ProvOrchestratorCluster)
}

// openSVCPublishRoutes writes the app's desired fragments on every gateway (the backend's
// PublishRoutes), on the connection b made where the route provisioning starts.
func (cluster *Cluster) openSVCPublishRoutes(b *osvcbackend.Backend, app *App, opensvcDNS string, gateways []string, desired map[string]string) error {
	return b.PublishRoutes(osvcbackend.RoutePublication{
		App:               app.Name,
		AppID:             app.GetId(),
		Namespace:         cluster.Name,
		Gateways:          gateways,
		OwnerPrefix:       osvcbackend.AppRouteFragmentPrefix(opensvcDNS),
		StaleBranchPrefix: osvcbackend.StaleBranchRoutePrefix(cluster.Name, app.Name),
		Desired:           desired,
	})
}

// openSVCWithdrawRoutes deletes the app's fragments from one gateway service.
func (cluster *Cluster) openSVCWithdrawRoutes(app *App, gwNamespace, gwService string) error {
	return cluster.openSVCBackend().WithdrawRoutes(gwNamespace, gwService, app.Name,
		osvcbackend.AppRouteFragmentPrefix(cluster.openSVCAppDNSName(app)), osvcbackend.StaleBranchRoutePrefix(cluster.Name, app.Name))
}

// The namespace's keys for the sidecars and jobs of its services (the backend's sensor.go).

// The templates of the collector API (opensvc-use-collector-api), the backend's collector.go:
// the parts a proxy's own template is made of (proxies.ClusterProvisioning), the database
// server's template and its provisioning.

func (cluster *Cluster) GetPodNetTemplate(collector opensvc.Collector, pod string, i int) string {
	return osvcbackend.CollectorPodNetTemplate(cluster.openSVCSettings(), collector, i)
}

func (cluster *Cluster) GetPodDiskTemplate(collector opensvc.Collector, pod string, agent string) string {
	return osvcbackend.CollectorPodDiskTemplate(cluster.openSVCSettings(), collector, pod)
}

func (cluster *Cluster) GetDockerDiskTemplate(collector opensvc.Collector) string {
	return osvcbackend.CollectorDockerDiskTemplate(cluster.openSVCSettings(), collector)
}

func (cluster *Cluster) GetPodPackageTemplate(collector opensvc.Collector, pod string) string {
	return osvcbackend.CollectorPodPackageTemplate(collector)
}

// GetProxiesEnv is the env section of a proxy's collector-API template. The VIP of
// ext-proxy-vip becomes the proxies' route address when none is set, as before.
func (cluster *Cluster) GetProxiesEnv(collector opensvc.Collector, servers string, agent opensvc.Host, prx DatabaseProxy) string {
	if cluster.Conf.ExtProxyVIP != "" && cluster.Conf.ProvProxRouteAddr == "" {
		cluster.Conf.ProvProxRouteAddr, cluster.Conf.ProvProxRoutePort = misc.SplitHostPort(cluster.Conf.ExtProxyVIP)
	}
	return osvcbackend.CollectorProxyEnvTemplate(collector, osvcbackend.CollectorProxyEnv{
		Host:              prx.GetHost(),
		Port:              prx.GetPort(),
		SphinxImg:         cluster.Conf.ProvSphinxImg,
		SphinxMem:         cluster.Conf.ProvSphinxMem,
		SphinxMaxChildren: cluster.Conf.ProvSphinxMaxChildren,
		MaxinfoPort:       cluster.Conf.MxsMaxinfoPort,
		VIPAddr:           cluster.Conf.ProvProxRouteAddr,
		VIPPort:           cluster.Conf.ProvProxRoutePort,
		VIPNetmask:        cluster.Conf.ProvProxRouteMask,
		WritePort:         prx.GetWritePort(),
		ReadWritePort:     prx.GetReadWritePort(),
		ReadPort:          prx.GetReadPort(),
		BinlogPort:        cluster.Conf.MxsBinlogPort,
		User:              prx.GetUser(),
		Password:          prx.GetPass(),
		APIAddr:           cluster.Conf.MonitorAddress + ":" + cluster.Conf.HttpPort,
		ClusterName:       cluster.GetClusterName(),
	}, servers, agent.Node_name)
}

// GenerateDBTemplate is the server's collector-API template: its pods on servers/ports, placed
// on agent. A Galera node that bootstraps its cluster becomes the cluster's virtual master.
func (server *ServerMonitor) GenerateDBTemplate(collector opensvc.Collector, servers []string, ports []string, agents []opensvc.Host, name string, agent string) (string, error) {
	cluster := server.ClusterGroup
	galera := false
	if collector.ProvMicroSrv == "docker" && len(servers) > 0 && cluster.isGaleraBootstrapNode(server) {
		cluster.vmaster = server
		galera = true
	}
	conf := osvcbackend.CollectorDBTemplate(cluster.openSVCSettings(), collector, osvcbackend.CollectorDB{
		ZFSFlashback:     cluster.GetConf().AutorejoinZFSFlashback && server.IsPrefered(),
		Snapshot:         server.IsPrefered() && cluster.Conf.ProvDiskSnapshot,
		SnapshotPool:     cluster.Conf.ProvDiskPool,
		SnapshotKeep:     cluster.Conf.ProvDiskSnapshotKeep,
		GaleraBootstrap:  galera,
		BootstrapCommand: galeraBootstrapCommand,
		DiskSize:         cluster.provDiskSizeForOpenSVC(),
		DBPassword:       cluster.GetDbPass(),
		DBUser:           cluster.GetDbUser(),
		GComm:            cluster.GetGComm(server),
		APIAddr:          cluster.Conf.MonitorAddress + ":" + cluster.Conf.HttpPort,
		ClusterName:      cluster.GetClusterName(),
		SSLCaUUID:        cluster.Conf.ProvSSLCaUUID,
		SSLCertUUID:      cluster.Conf.ProvSSLCertUUID,
		SSLKeyUUID:       cluster.Conf.ProvSSLKeyUUID,
		ServerID:         string(server.Id[2:10]),
	}, servers, ports, agent)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlDbg, conf)
	return conf, nil
}

// Where a service runs, as the agent says (the backend's placement.go).

// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

// Start priority of the services in the orchestrator (DEFAULT.priority, smaller first,
// default 50): when a node boots and hits node.max_parallel, databases are served before
// the proxies that route to them and before the apps that connect through the proxies;
// the cluster's system services (dns at 5) keep going first. An engine server rendered
// from an app template is a database. The key is honoured only for an API identity holding
// the orchestrator's "prioritizer" grant (silently dropped otherwise).
const openSVCPriorityApp = "30"

/*func (cluster *Cluster) OpenSVCGetVolumeSystemSection() map[string]string {
	svcvol := make(map[string]string)
	svcvol["name"] = "{name}-system"
	svcvol["pool"] = cluster.Conf.ProvVolumeSystem
	svcvol["size"] = cluster.Conf.ProvDiskSystemSize + "g"
	return svcvol
}*/

// openSVCResizer resizes the container cgroup live through the OpenSVC PG update
// API (om3 v3). The client can-change script (if any) still gates feasibility.
type openSVCResizer struct{ cluster *Cluster }

func (r openSVCResizer) CanConfigResize(server *ServerMonitor, grow bool) (ResizeFeasibility, error) {
	return r.cluster.RunDynamicResourceCanChangeScript(server, grow)
}

func (r openSVCResizer) ConfigResize(server *ServerMonitor, grow bool) (bool, error) {
	return r.cluster.openSVC().ResizeMemory(r.cluster.openSVCDatabaseOf(server))
}

func (r openSVCResizer) ConfigResizeApp(app *App, grow bool) (bool, error) {
	return r.cluster.openSVC().ResizeApp(r.cluster.openSVCAppOf(app))
}

func (r openSVCResizer) ResizeDisk(server *ServerMonitor, gb int) (bool, error) {
	return r.cluster.openSVC().ResizeDisk(r.cluster.openSVCDatabaseOf(server), gb)
}

func (r openSVCResizer) ResizeAppDisk(app *App, gb int) (bool, error) {
	return r.cluster.openSVC().ResizeAppDisk(r.cluster.openSVCAppOf(app), gb)
}

// The container cap on the om3 PG slice (prov-db-docker-run-args-limit = false) is written
// as pg_cpu_quota/pg_mem_limit keywords, but om3 (rc43) applies them to the systemd slice
// ONLY on an `instance pg update`, never at instance start: belair and mahebourg ran with
// CPUQuotaPerSecUSec=infinity on preprod although their definitions carried the keywords
// (2026-10-06). A start or provision therefore arms this cookie, and the first tick that
// sees the server connected runs the pg update on its node.
const cookiePGCapPending = "cookie_pgcap"

// ArmOpenSVCPGCap marks the server for a pg update once it is up (no-op when the cap lives
// in the docker run args or outside OpenSVC v3).
func (server *ServerMonitor) ArmOpenSVCPGCap() {
	cluster := server.ClusterGroup
	if cluster.GetOrchestrator() != config.ConstOrchestratorOpenSVC || cluster.Conf.ProvOpensvcUseCollectorAPI || cluster.Conf.ProvDBDockerRunArgsLimit {
		return
	}
	server.createCookie(cookiePGCapPending)
}

// openSVCDesiredPGCap is the cap the server's definition must carry when it lives on the
// PG slice: the same values GenerateDBTemplateV3 and the engine app template render.
func (cluster *Cluster) openSVCDesiredPGCap(server *ServerMonitor) map[string]string {
	kv := map[string]string{"pg_mem_limit": strconv.FormatInt(int64(cluster.GetDBContainerMemoryCapMB())*1024*1024, 10)}
	if q := OpenSVCCPUQuotaKeyword(cluster.cpuQuotaCoresOnNode(serverNode(server), cluster.GetDBContainerCPUCapCores())); q != "" {
		kv["pg_cpu_quota"] = q
	}
	return kv
}

// writeOpenSVCRootPassword writes the database root password in the cluster's OpenSVC env
// secret, through the v2 or v3 API the agent speaks, and reports it to the stores. A failure
// keeps WARN0275 open (checkOpenSVCRootPassword writes the key again), a success closes it:
// a reprovision would otherwise start the databases with the old password (#2255). A write
// overlapped by a later one (a rotation during a retry) leaves the state open: which value
// the agent kept is unknown, the retry writes the current one.
func (cluster *Cluster) writeOpenSVCRootPassword(svc opensvc.Collector, password string) error {
	c := &cluster.secretKv
	c.mu.Lock()
	c.orchestratorWrites++
	write := c.orchestratorWrites
	c.mu.Unlock()
	// through the store writer: it saves the superseded value to MYSQL_ROOT_PASSWORD_OLD before
	// it overwrites the key, within one bounded budget (#2356). A direct write here would leave the
	// queue nothing to save: the old password would be lost.
	_, err := cluster.openSVCStore().WriteWith(context.Background(), svc, []credstore.StoreItem{{
		Entry: orchestratorStoreEntry, Key: "MYSQL_ROOT_PASSWORD", Version: cluster.selfVersion(password),
	}}, cluster.storeTimeout())
	c.mu.Lock()
	wasBehind := c.orchestratorBehind != ""
	c.orchestratorTried = time.Now()
	switch {
	case err != nil:
		c.orchestratorBehind = err.Error()
	case write != c.orchestratorWrites:
		c.orchestratorBehind = "a later write overlapped this one"
	default:
		c.orchestratorBehind = ""
	}
	c.mu.Unlock()
	if err != nil {
		// once per state: the retries of an open WARN0275 log at debug
		level := config.LvlErr
		if wasBehind {
			level = config.LvlDbg
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, level, "Can not write MYSQL_ROOT_PASSWORD in the OpenSVC secret %s/sec/env: %s", cluster.Name, err)
		return err
	}
	cluster.reportOrchestratorSecret("env", "MYSQL_ROOT_PASSWORD", password)
	return nil
}

// checkOpenSVCRootPassword runs at each tick on the active monitor. After the start it reads
// the env secret (v3 agents), every secret-kv-retry-interval until the agent answers, and
// opens WARN0275 when it holds another password than the current one: a state lost at a
// restart or a failover is found again. While the secret is
// behind, WARN0275 is raised and, every secret-kv-retry-interval, the current database
// password is written again. Both run in the background: never blocks the tick.
func (cluster *Cluster) checkOpenSVCRootPassword() {
	c := &cluster.secretKv
	c.mu.Lock()
	why, tried, checked := c.orchestratorBehind, c.orchestratorTried, c.orchestratorChecked
	c.mu.Unlock()
	retry := time.Duration(cluster.Conf.SecretKvRetryInterval) * time.Second
	if retry <= 0 {
		retry = time.Minute
	}
	if !checked {
		// read again every interval until the agent answers: after a failover it may not yet
		if time.Since(tried) >= retry && c.orchestratorWriting.CompareAndSwap(false, true) {
			go func() {
				defer c.orchestratorWriting.Store(false)
				answered := cluster.verifyOpenSVCRootPassword(cluster.OpenSVCConnect())
				c.mu.Lock()
				if answered {
					c.orchestratorChecked = true
				} else if c.orchestratorBehind == "" {
					c.orchestratorTried = time.Now()
				}
				c.mu.Unlock()
			}()
		}
	}
	if why == "" {
		return
	}
	cluster.SecurityStateMachine.AddState("WARN0275", state.State{ErrType: "WARNING", ErrFrom: "SECURITY",
		ErrDesc: fmt.Sprintf(clusterError["WARN0275"], cluster.Name, why)})
	if time.Since(tried) < retry || !c.orchestratorWriting.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer c.orchestratorWriting.Store(false)
		cluster.writeOpenSVCRootPassword(cluster.OpenSVCConnect(), cluster.GetDbPass())
	}()
}

// verifyOpenSVCRootPassword compares the env secret's MYSQL_ROOT_PASSWORD with the current
// database password and marks the secret behind when they differ (the next tick writes it).
// It returns whether the agent answered: false on a v2 agent until the version is known, or
// when the agent is unreachable, so the caller reads again. A v2 agent has no read of a key:
// nothing is checked. A missing secret raises nothing: a cluster monitored, not provisioned,
// on OpenSVC has none.
func (cluster *Cluster) verifyOpenSVCRootPassword(svc opensvc.Collector) bool {
	if !svc.IsV3() {
		return cluster.GetOrchestratorVersion() == "v2" || svc.UseCollectorAPI
	}
	cur, err := cluster.openSVC().EnvSecretKey(svc, "MYSQL_ROOT_PASSWORD")
	var se *opensvc.StatusError
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlDbg, "Can not read MYSQL_ROOT_PASSWORD of the OpenSVC secret %s/sec/env: %s", cluster.Name, err)
		return errors.As(err, &se) && se.StatusCode == http.StatusNotFound
	}
	if string(cur) == cluster.GetDbPass() {
		return true
	}
	c := &cluster.secretKv
	c.mu.Lock()
	if c.orchestratorBehind == "" {
		c.orchestratorBehind = "found at start: it differs from the current password"
		c.orchestratorTried = time.Time{}
	}
	c.mu.Unlock()
	return true
}

// seedOrchestratorPasswords writes the provisioning's password keys of the env secret through
// the store writer (#2356): REPLICATION_MANAGER_PASSWORD (the admin API password, copied to the
// orchestrator secret only, never to the Chain/Vault, rule 6), MYSQL_ROOT_PASSWORD and
// SHARDPROXY_ROOT_PASSWORD. A reprovision over an existing secret keeps the superseded value in
// <KEY>_OLD, as a rotation does. The database and proxy passwords then go to the stores as a
// version (reportOrchestratorSecret). It returns the error of each key it could not write.
func (cluster *Cluster) seedOrchestratorPasswords(svc opensvc.Collector) map[string]error {
	values := []struct{ key, value string }{
		{"REPLICATION_MANAGER_PASSWORD", cluster.GetAPIUsers()["admin"].Password},
		{"MYSQL_ROOT_PASSWORD", cluster.GetDbPass()},
		{"SHARDPROXY_ROOT_PASSWORD", cluster.GetShardPass()},
	}
	items := make([]credstore.StoreItem, 0, len(values))
	for _, kv := range values {
		// written even when empty, as before: a service template may reference the key
		items = append(items, credstore.StoreItem{Entry: orchestratorStoreEntry, Key: kv.key, Version: cluster.selfVersion(kv.value)})
	}
	// one budget for the three keys, as a queue pass (#2357 review)
	failed, err := cluster.openSVCStore().WriteWith(context.Background(), svc, items, cluster.storeTimeout())
	errs := make(map[string]error)
	for _, it := range failed {
		errs[it.Key] = err
	}
	for _, kv := range values {
		if _, ko := errs[kv.key]; ko {
			// not written: the version queue retries it, as it does a Vault entry; the direct
			// write it replaced was followed by an unconditional queue push (#2357 review)
			cluster.queueOrchestrator(kv.key, kv.value)
			continue
		}
		if kv.key != "REPLICATION_MANAGER_PASSWORD" {
			cluster.reportOrchestratorSecret("env", kv.key, kv.value)
		}
	}
	return errs
}

// openSVCCertFailed reports whether the last p12 load failed.
func (cluster *Cluster) openSVCCertFailed() bool {
	return cluster.openSVCCert.Failed()
}
