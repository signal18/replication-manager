// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/credstore"
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	osvcbackend "github.com/signal18/replication-manager/plugins/orchestrators/opensvc"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/state"
)

// openSVCOrchestrator is the OpenSVC backend of the Orchestrator interface. Migration step
// 1: every method calls the OpenSVC* method of prov_opensvc*.go as the switch statements of
// prov.go call it today; the methods move here as their callers go through the interface.
type openSVCOrchestrator struct {
	unsupportedOrchestrator
	cluster *Cluster
	name    string
}

var _ Orchestrator = (*openSVCOrchestrator)(nil)

func newOpenSVCOrchestrator(cluster *Cluster, name string) *openSVCOrchestrator {
	o := &openSVCOrchestrator{cluster: cluster, name: name}
	o.unsupportedOrchestrator.orch = o
	return o
}

func (o *openSVCOrchestrator) Name() string { return o.name }
func (o *openSVCOrchestrator) Type() string { return config.ConstOrchestratorOpenSVC }

func (o *openSVCOrchestrator) Traits() OrchestratorTraits {
	return OrchestratorTraits{
		IsContainer:         true,
		HasDNS:              true,
		HasSharedSecret:     true,
		HasPlacement:        true,
		HasPlanDisk:         true,
		HasImage:            true,
		RunsJobsInContainer: true,
		StartFetchesConfig:  true,
		ProvisionsNewHosts:  true,
		HasTerminal:         true,
		HasAtomicRestart:    true,
		AppResourceSensor:   true,
		MakesDiskFS:         true,
		// the rolling upgrade pushes each definition first (update-opensvc-template)
		DefinitionPushedBeforeRestart: true,
		HasServiceConfigKeys:          true,
	}
}

func (o *openSVCOrchestrator) Layout(server *ServerMonitor) ServiceLayout {
	return o.cluster.databaseLayout(server)
}

func (o *openSVCOrchestrator) ProxyLayout(prx DatabaseProxy) ServiceLayout {
	return o.cluster.proxyLayout(prx)
}

// Check asks the daemon for its nodes: reachable, certificate or account accepted.
func (o *openSVCOrchestrator) Check() error {
	_, err := o.Nodes()
	return err
}

func (o *openSVCOrchestrator) Nodes() ([]Agent, error) { return o.cluster.OpenSVCGetNodes() }

func (o *openSVCOrchestrator) Storages() ([]Storage, error) {
	pools, err := o.cluster.OpenSVCGetPoolInfoList()
	if err != nil {
		return nil, err
	}
	storages := make([]Storage, 0, len(pools))
	for _, pool := range pools {
		storages = append(storages, Storage{Name: pool.Name, Type: "pool", Shared: pool.Shared, Capabilities: pool.Capabilities})
	}
	return storages, nil
}

func (o *openSVCOrchestrator) NodeStats() ([]NodeStats, error) {
	svc := o.cluster.OpenSVCConnect()
	return svc.GetDaemonNodeStats()
}

func (o *openSVCOrchestrator) ProvisionDatabaseService(server *ServerMonitor) error {
	return o.cluster.OpenSVCProvisionDatabaseService(server)
}

func (o *openSVCOrchestrator) UnprovisionDatabaseService(server *ServerMonitor) error {
	return o.cluster.OpenSVCUnprovisionDatabaseService(server)
}

func (o *openSVCOrchestrator) StartDatabaseService(server *ServerMonitor) error {
	return o.cluster.OpenSVCStartDatabaseService(server)
}

func (o *openSVCOrchestrator) StopDatabaseService(server *ServerMonitor) error {
	return o.cluster.OpenSVCStopDatabaseService(server)
}

// RestartDatabaseService is the atomic restart of one resource (container#jobs); without a
// resource id the caller runs stop, wait, start, as prov.go does today.
func (o *openSVCOrchestrator) RestartDatabaseService(server *ServerMonitor, node string, rid string) error {
	if rid == "" {
		return notSupported("RestartDatabaseService", o)
	}
	return o.cluster.OpenSVCRestartDatabaseService(server, node, rid)
}

// FreezeDatabaseService and UnfreezeDatabaseService are the v3 instance freeze; on the
// collector API (v2) they do nothing, as prov.go's today.
func (o *openSVCOrchestrator) FreezeDatabaseService(server *ServerMonitor) error {
	return o.cluster.openSVCFreezeDatabaseService(server)
}

func (o *openSVCOrchestrator) UnfreezeDatabaseService(server *ServerMonitor) error {
	return o.cluster.openSVCUnfreezeDatabaseService(server)
}

func (o *openSVCOrchestrator) UpdateDatabaseServiceConfig(server *ServerMonitor, forcePull bool) error {
	return o.cluster.OpenSVCUpdateDatabaseServiceConfig(server, forcePull)
}

// RefreshDatabaseServiceDefinition is the full re-render and push of the service definition
// (OpenSVCUpdateDatabaseTemplate), the v3 API only: the collector API has no such call.
// keepImage is the restart rule of UpgradeDatabaseDeploymentOnStart (#1861), which calls it
// through the interface (#2686).
func (o *openSVCOrchestrator) RefreshDatabaseServiceDefinition(server *ServerMonitor, keepImage bool) error {
	svc := o.cluster.OpenSVCConnect()
	if !svc.IsV3() {
		return notSupported("RefreshDatabaseServiceDefinition", o)
	}
	if keepImage {
		if img := o.cluster.openSVCCurrentDatabaseImage(server); img != "" && img != o.cluster.Conf.ProvDbImg {
			o.cluster.LogModulePrintf(o.cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
				"Restart keeps the image %s runs (%s), prov-db-image %s is for the rolling upgrade", server.URL, img, o.cluster.Conf.ProvDbImg)
			server.DeployImageOverride = img
			defer func() { server.DeployImageOverride = "" }()
		}
	}
	return o.cluster.OpenSVCUpdateDatabaseTemplate(server)
}

// ArmDatabaseResourceCap arms the pg update of the PG slice (ArmOpenSVCPGCap).
func (o *openSVCOrchestrator) ArmDatabaseResourceCap(server *ServerMonitor) error {
	server.ArmOpenSVCPGCap()
	return nil
}

// ApplyDatabaseResourceCap runs the armed pg update and the cap reconciliation, off the tick.
func (o *openSVCOrchestrator) ApplyDatabaseResourceCap(server *ServerMonitor) error {
	server.ApplyOpenSVCPGCapIfPending()
	return nil
}

// PrepareTestDatabase creates the jobs table the dbjobs container reads.
func (o *openSVCOrchestrator) PrepareTestDatabase(server *ServerMonitor) error {
	return server.JobsCreateTable()
}

// DatabaseResizer is the live pg update of the container cgroup.
func (o *openSVCOrchestrator) DatabaseResizer() (ResourceResizer, error) {
	return openSVCResizer{o.cluster}, nil
}

// ResizeDatabaseCPU moves pg_cpu_quota on the PG slice, v3 only, when the cap lives on the
// slice (prov-db-docker-run-args-limit off).
func (o *openSVCOrchestrator) ResizeDatabaseCPU(server *ServerMonitor, grow bool) error {
	if o.cluster.Conf.ProvDBDockerRunArgsLimit {
		return notSupported("ResizeDatabaseCPU", o)
	}
	if svc := o.cluster.OpenSVCConnect(); svc.IsV3() {
		if err := o.cluster.openSVCResizeCPU(server); err != nil {
			return fmt.Errorf("Live cpu cgroup resize failed on %s (DB tuning applied, container cap unchanged): %s", server.URL, err)
		}
	}
	return nil
}

// PushDatabaseServiceDefinition is update-opensvc-template (OpenSVCUpdateDatabaseTemplate).
func (o *openSVCOrchestrator) PushDatabaseServiceDefinition(server *ServerMonitor) error {
	return o.cluster.OpenSVCUpdateDatabaseTemplate(server)
}

// RunsJobsContainer: the jobs container of a docker or podman service.
func (o *openSVCOrchestrator) RunsJobsContainer() bool {
	return o.cluster.Conf.ProvType == "docker" || o.cluster.Conf.ProvType == "podman"
}

// ServiceDomain: <cluster>.svc.<prov-orchestrator-cluster> with prov-net-cni.
func (o *openSVCOrchestrator) ServiceDomain(clusterName string) (string, error) {
	if !o.cluster.Conf.ProvNetCNI {
		return "", notSupported("ServiceDomain", o)
	}
	return "." + clusterName + ".svc." + o.cluster.Conf.ProvOrchestratorCluster, nil
}

func (o *openSVCOrchestrator) DatabaseServiceDefinition(server *ServerMonitor) ([]byte, error) {
	return o.cluster.GetDatabaseServiceConfig(server), nil
}

// RenderDatabaseServiceDefinition renders the database template of the API version in use.
func (o *openSVCOrchestrator) RenderDatabaseServiceDefinition(server *ServerMonitor) error {
	var err error
	if svc := o.cluster.OpenSVCConnect(); svc.IsV3() {
		_, err = server.GenerateDBTemplateV3()
	} else {
		_, err = server.GenerateDBTemplateV2()
	}
	return err
}

func (o *openSVCOrchestrator) DatabaseServiceImage(server *ServerMonitor) (string, error) {
	img := o.cluster.openSVCCurrentDatabaseImage(server)
	if img == "" {
		return "", fmt.Errorf("image of %s unknown: the service configuration could not be read", server.URL)
	}
	return img, nil
}

func (o *openSVCOrchestrator) DatabaseWorkingNode(server *ServerMonitor) (string, error) {
	if err := o.cluster.openSVCRefreshWorkingAgent(server); err != nil {
		return "", err
	}
	return server.GetWorkingAgent(), nil
}

// openSVCNotSupported turns the OpenSVC API-version refusals into the interface's sentinel;
// the OpenSVC sentinels stay until their last direct caller goes (migration step 3).
func openSVCNotSupported(err error) error {
	if errors.Is(err, ErrOpenSVCAbortNotSupported) || errors.Is(err, ErrOpenSVCClearNotSupported) {
		return fmt.Errorf("%w: %w", ErrOrchestratorNotSupported, err)
	}
	return err
}

func (o *openSVCOrchestrator) AbortDatabaseService(server *ServerMonitor) error {
	return openSVCNotSupported(o.cluster.OpenSVCAbortDatabaseService(server))
}

func (o *openSVCOrchestrator) ClearDatabaseInstanceState(server *ServerMonitor, node string) error {
	return openSVCNotSupported(o.cluster.OpenSVCClearDatabaseInstanceState(server, node))
}

// RemoveDatabaseBootstrapOption is the v3 patch of container#db.command, the one a start that
// joins applies (galeraCommandPatch). v2 keeps the option in a per-pod section, not covered, as
// at a start (#2350); the collector API has no such call.
func (o *openSVCOrchestrator) RemoveDatabaseBootstrapOption(server *ServerMonitor) error {
	svc := o.cluster.OpenSVCConnect()
	if o.cluster.Conf.ProvOpensvcUseCollectorAPI || !svc.IsV3() {
		return notSupported("RemoveDatabaseBootstrapOption", o)
	}
	return o.cluster.openSVCRemoveGaleraBootstrapCommandV3(svc, server)
}

func (o *openSVCOrchestrator) ProvisionProxyService(prx DatabaseProxy) error {
	return o.cluster.OpenSVCProvisionProxyService(prx)
}

func (o *openSVCOrchestrator) UnprovisionProxyService(prx DatabaseProxy) error {
	return o.cluster.OpenSVCUnprovisionProxyService(prx)
}

func (o *openSVCOrchestrator) StartProxyService(prx DatabaseProxy) error {
	return o.cluster.OpenSVCStartProxyService(prx)
}

func (o *openSVCOrchestrator) StopProxyService(prx DatabaseProxy) error {
	return o.cluster.OpenSVCStopProxyService(prx)
}

func (o *openSVCOrchestrator) RefreshProxyWorkingAgent(proxy *Proxy) error {
	return o.cluster.openSVCRefreshProxyWorkingAgent(proxy)
}

func (o *openSVCOrchestrator) ProxyWorkingNode(prx DatabaseProxy) (string, error) {
	if err := prx.GetWorkingOrchestratorNode(); err != nil {
		return "", err
	}
	return prx.GetWorkingAgent(), nil
}

func (o *openSVCOrchestrator) AbortProxyService(prx DatabaseProxy) error {
	return openSVCNotSupported(o.cluster.OpenSVCAbortProxyService(prx))
}

func (o *openSVCOrchestrator) ClearProxyInstanceState(prx DatabaseProxy, node string) error {
	return openSVCNotSupported(o.cluster.OpenSVCClearProxyInstanceState(prx, node))
}

func (o *openSVCOrchestrator) ProvisionAppService(app *App) error {
	return o.cluster.OpenSVCProvisionAppService(app)
}

func (o *openSVCOrchestrator) UnprovisionAppService(app *App) error {
	return o.cluster.OpenSVCUnprovisionAppService(app)
}

func (o *openSVCOrchestrator) StartAppService(app *App, node string) error {
	return o.cluster.OpenSVCStartAppService(app, node)
}

func (o *openSVCOrchestrator) StopAppService(app *App, node string) error {
	return o.cluster.OpenSVCStopAppService(app, node)
}

func (o *openSVCOrchestrator) RestartAppService(app *App, node string, rid string) error {
	return o.cluster.OpenSVCRestartAppService(app, node, rid)
}

func (o *openSVCOrchestrator) UpdateAppConfig(app *App) error {
	return o.cluster.OpenSVCUpdateAppConfig(app)
}

func (o *openSVCOrchestrator) AppConfigCurrent(app *App) (bool, error) {
	return o.cluster.OpenSVCAppConfigCurrent(app)
}

func (o *openSVCOrchestrator) RefreshAppServiceDefinition(app *App) error {
	return o.cluster.OpenSVCUpdateAppTemplate(app)
}

func (o *openSVCOrchestrator) ProvisionAppRoutes(app *App) error {
	return o.cluster.OpenSVCProvisionRoute(app)
}

func (o *openSVCOrchestrator) WithdrawAppRoutes(app *App) error {
	return o.cluster.withdrawGatewayRoutes(app)
}

func (o *openSVCOrchestrator) AbortAppService(app *App) error {
	return openSVCNotSupported(o.cluster.OpenSVCAbortAppService(app))
}

func (o *openSVCOrchestrator) ClearAppInstanceState(app *App, node string) error {
	return openSVCNotSupported(o.cluster.OpenSVCClearAppInstanceState(app, node))
}

func (o *openSVCOrchestrator) AppResourceCap(app *App) (int, int, error) {
	return o.cluster.openSVCAppResourceCap(app)
}

func (o *openSVCOrchestrator) ApplyAppResourceCap(app *App) error {
	app.ApplyOpenSVCPGCapIfPending()
	return nil
}

func (o *openSVCOrchestrator) AppConfigKey(app *App, key string) ([]byte, error) {
	svc := o.cluster.OpenSVCConnect()
	return svc.GetConfigKeyValueV3(o.cluster.Name, app.Name, key)
}

func (o *openSVCOrchestrator) SetAppConfigKey(app *App, key string, value string) error {
	svc := o.cluster.OpenSVCConnect()
	return svc.CreateConfigKeyValue(o.cluster.Name, app.Name, key, value)
}

// WithdrawDroppedApp withdraws the app's gateway routes and the managed CNAMEs of its routes
// (curepipe 2026-10-02: a dropped app kept its HAProxy fragment and its CNAME).
func (o *openSVCOrchestrator) WithdrawDroppedApp(app *App, appcnf *config.AppConfig) error {
	cluster := o.cluster
	if err := cluster.withdrawGatewayRoutes(app); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Drop app %s: gateway routes not withdrawn: %s", app.GetName(), err)
	}
	if appcnf != nil && appcnf.Deployment != nil {
		for _, route := range appcnf.Deployment.Routes {
			if route.CName == "" {
				continue
			}
			if _, managed := cluster.ManagedHostCNAME(route.CName); managed {
				if err := cluster.BashScriptDeprovDNS(route.CName); err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Drop app %s: CNAME %s not removed: %s", app.GetName(), route.CName, err)
				}
			}
		}
	}
	return nil
}

// ScrapeResourceSensors reads the om3 pg metrics of the agents (openSVCScrapeComputeSensors).
func (o *openSVCOrchestrator) ScrapeResourceSensors() error {
	o.cluster.openSVCScrapeComputeSensors()
	return nil
}

// ReloadAppService runs the app's task#reload on each node (reloadAppTask).
func (o *openSVCOrchestrator) ReloadAppService(app *App) error {
	return o.cluster.reloadAppTask(app)
}

// AppInstanceNodes reads the instances of the app service from the v3 daemon state; the v2
// collector API acts on the service as a whole.
func (o *openSVCOrchestrator) AppInstanceNodes(app *App) ([]string, error) {
	svc := o.cluster.OpenSVCConnect()
	if !svc.IsV3() {
		return nil, notSupported("AppInstanceNodes", o)
	}
	return svc.GetServiceNodeFromStateV3(app.GetServiceName())
}

// AppServiceStopped reads the instances of the app service from the v3 daemon state
// (openSVCInstancesStopped); the v2 collector API does not tell.
func (o *openSVCOrchestrator) AppServiceStopped(app *App, node string) (bool, string, error) {
	svc := o.cluster.OpenSVCConnect()
	if !svc.IsV3() {
		return false, "", notSupported("AppServiceStopped", o)
	}
	states, err := svc.GetInstanceStatesV3(app.GetServiceName())
	if err != nil {
		return false, "", err
	}
	return osvcbackend.InstancesStopped(states, node)
}

// ServiceInstances reads the instances of a service from the v3 daemon state, as AppServiceStopped
// does; the v2 collector API does not tell.
func (o *openSVCOrchestrator) ServiceInstances(serviceName string) ([]ServiceInstance, error) {
	svc := o.cluster.OpenSVCConnect()
	if !svc.IsV3() {
		return nil, notSupported("ServiceInstances", o)
	}
	states, err := svc.GetInstanceStatesV3(serviceName)
	if err != nil {
		return nil, err
	}
	out := make([]ServiceInstance, 0, len(states))
	for _, st := range states {
		out = append(out, ServiceInstance{Node: st.Node, Avail: st.Avail, MonitorState: st.MonitorState, Frozen: st.Frozen,
			Stopped: st.Stopped, Provisioned: st.Provisioned})
	}
	return out, nil
}

func (o *openSVCOrchestrator) SecretStore() orchestratorStore { return o.cluster.openSVCStore() }

// ServerSecretStore is system/sec/repman reached through this cluster's agent; the namespace is
// the server level's own.
func (o *openSVCOrchestrator) ServerSecretStore(plugin string, namespace string) (credstore.StoreWriter, error) {
	if plugin != config.ConstSecretKvPluginOpenSVC {
		return nil, errServerStoreOrchestrator
	}
	s := o.cluster.openSVCStoreOf(config.ConstSecretKvOpenSVCServerNamespace, config.ConstSecretKvOpenSVCServerObject)
	s.Prefixed = true
	return s, nil
}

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
	svc := o.cluster.OpenSVCConnect()
	if svc.IsV3() {
		return svc.CreateConfigKeyValue(o.cluster.Name, "env", key, value)
	}
	return svc.CreateConfigKeyValueV2(o.cluster.Name, "env", key, value)
}

// CheckDatabaseSecret is the WARN0275 check of the env secret's MYSQL_ROOT_PASSWORD.
func (o *openSVCOrchestrator) CheckDatabaseSecret() error {
	o.cluster.checkOpenSVCRootPassword()
	return nil
}

func (o *openSVCOrchestrator) RotateDatabasePassword(password string) error {
	return o.cluster.writeOpenSVCRootPassword(o.cluster.OpenSVCConnect(), password)
}

func (o *openSVCOrchestrator) UnprovisionSecret() error {
	o.cluster.OpenSVCUnprovisionSecret()
	return nil
}

// TerminalCommand is the shell served in the service's container (gotty), as api.go opens it.
func (o *openSVCOrchestrator) TerminalCommand(req TerminalRequest) (TerminalCommand, error) {
	rid := req.RID
	if rid == "" {
		var ok bool
		if rid, ok = o.DefaultContainer(req.Target); !ok {
			return TerminalCommand{}, fmt.Errorf("no default container for a %s terminal", req.Target)
		}
	}
	url, node, version := o.cluster.GetGottyServer(req.ServiceName, rid, req.Agent)
	return TerminalCommand{URL: url, Node: node, Version: version}, nil
}

// DefaultContainer: the database and app containers; a proxy terminal names its resource.
func (o *openSVCOrchestrator) DefaultContainer(target TerminalTarget) (string, bool) {
	switch target {
	case TerminalTargetServer:
		return "container#db", true
	case TerminalTargetApp:
		return "container#app", true
	}
	return "", false
}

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

// openSVCLog is the orchestrator module's logger, as the backend calls it.
func (cluster *Cluster) openSVCLog(level string, format string, args ...interface{}) {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, level, format, args...)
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

// openSVCBackend connects to the agent and returns the backend for one action.
func (cluster *Cluster) openSVCBackend() *osvcbackend.Backend {
	return cluster.openSVCBackendWith(cluster.OpenSVCConnect())
}

// openSVCBackendWith is the backend on a connection already made.
func (cluster *Cluster) openSVCBackendWith(svc opensvc.Collector) *osvcbackend.Backend {
	return &osvcbackend.Backend{
		Svc: svc,
		Settings: osvcbackend.ActionSettings{
			UseCollectorAPI:      cluster.Conf.ProvOpensvcUseCollectorAPI,
			UseOrchestratedStart: cluster.Conf.ProvOpensvcUseOrchestratedStart,
			V3ProvisionDelay:     cluster.Conf.ProvOpensvcV3ProvisionDelay,
		},
		Log: cluster.openSVCLog,
		OpenState: func(code string) {
			cluster.SetState(code, state.State{ErrType: "WARNING", ErrDesc: clusterError[code], ErrFrom: "TOPO"})
		},
		SetVolumeRefusal: cluster.setVolumeResizeRefusal,
	}
}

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

// openSVCHandle is a service as the OpenSVC backend asks for it (osvcbackend.Handle).
type openSVCHandle struct {
	running func() string
	agent   func() (opensvc.Host, error)
	agents  func() ([]opensvc.Host, error)
	started func()
}

func (h openSVCHandle) RunningNode() string { return h.running() }

func (h openSVCHandle) CollectorAgent() (opensvc.Host, error) { return h.agent() }

func (h openSVCHandle) CollectorAgents() ([]opensvc.Host, error) {
	if h.agents == nil {
		return nil, errors.New("no agent list for this service")
	}
	return h.agents()
}

func (h openSVCHandle) Started() {
	if h.started != nil {
		h.started()
	}
}

// openSVCDatabaseHandle: a database runs where its working agent is (placementNode).
func openSVCDatabaseHandle(server *ServerMonitor) openSVCHandle {
	cluster := server.ClusterGroup
	return openSVCHandle{
		running: server.placementNode,
		agent:   func() (opensvc.Host, error) { return cluster.OpenSVCFoundDatabaseAgent(server) },
	}
}

func (cluster *Cluster) openSVCProxyHandle(prx DatabaseProxy) openSVCHandle {
	return openSVCHandle{
		running: prx.GetAgent,
		agent:   func() (opensvc.Host, error) { return cluster.FoundProxyAgent(prx) },
	}
}

// openSVCAppHandle: an app started or restarted arms the pg update of its cap.
func (cluster *Cluster) openSVCAppHandle(app *App) openSVCHandle {
	return openSVCHandle{
		running: app.GetAgent,
		agent:   func() (opensvc.Host, error) { return cluster.OpenSVCFoundAppAgent(app) },
		agents:  func() ([]opensvc.Host, error) { return cluster.FoundAllAppAgents(app) },
		started: app.ArmOpenSVCPGCap,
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
