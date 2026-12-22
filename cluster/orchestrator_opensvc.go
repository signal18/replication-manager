// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"fmt"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/credstore"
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
// keepImage is the restart rule of UpgradeDatabaseDeploymentOnStart (#1861), which keeps
// calling its own copy until migration step 4 routes it here.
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
	return openSVCInstancesStopped(states, node)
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
	return &openSVCStore{cluster: o.cluster, namespace: config.ConstSecretKvOpenSVCServerNamespace, object: config.ConstSecretKvOpenSVCServerObject, prefixed: true}, nil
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
