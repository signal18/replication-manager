// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/signal18/replication-manager/share"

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

// The Service of the OpenSVC backend: each method resolves the description to its service
// (serviceOf) and calls what the per-kind method of the same action called.

func (o *openSVCOrchestrator) Provision(d ServiceDescription) error {
	ref := o.cluster.serviceOf(d)
	switch d.Kind {
	case orchestrators.KindDatabase:
		return o.cluster.OpenSVCProvisionDatabaseService(ref.server)
	case orchestrators.KindProxy:
		return o.cluster.OpenSVCProvisionProxyService(ref.proxy)
	case orchestrators.KindApp:
		return o.cluster.OpenSVCProvisionAppService(ref.app)
	}
	return o.unsupportedOrchestrator.Provision(d)
}

func (o *openSVCOrchestrator) Unprovision(d ServiceDescription) error {
	ref := o.cluster.serviceOf(d)
	switch d.Kind {
	case orchestrators.KindDatabase:
		return o.cluster.OpenSVCUnprovisionDatabaseService(ref.server)
	case orchestrators.KindProxy:
		return o.cluster.OpenSVCUnprovisionProxyService(ref.proxy)
	case orchestrators.KindApp:
		return o.cluster.OpenSVCUnprovisionAppService(ref.app)
	}
	return o.unsupportedOrchestrator.Unprovision(d)
}

func (o *openSVCOrchestrator) Start(d ServiceDescription, node string) error {
	ref := o.cluster.serviceOf(d)
	switch d.Kind {
	case orchestrators.KindDatabase:
		return o.cluster.OpenSVCStartDatabaseService(ref.server)
	case orchestrators.KindProxy:
		return o.cluster.OpenSVCStartProxyService(ref.proxy)
	case orchestrators.KindApp:
		return o.cluster.OpenSVCStartAppService(ref.app, node)
	}
	return o.unsupportedOrchestrator.Start(d, node)
}

func (o *openSVCOrchestrator) Stop(d ServiceDescription, node string) error {
	ref := o.cluster.serviceOf(d)
	switch d.Kind {
	case orchestrators.KindDatabase:
		return o.cluster.OpenSVCStopDatabaseService(ref.server)
	case orchestrators.KindProxy:
		return o.cluster.OpenSVCStopProxyService(ref.proxy)
	case orchestrators.KindApp:
		return o.cluster.OpenSVCStopAppService(ref.app, node)
	}
	return o.unsupportedOrchestrator.Stop(d, node)
}

// Restart: a database's is the atomic restart of one resource (container#jobs); without a
// resource id the caller runs stop, wait, start, as prov.go does today. An app's restart.
func (o *openSVCOrchestrator) Restart(d ServiceDescription, node string, rid string) error {
	ref := o.cluster.serviceOf(d)
	switch d.Kind {
	case orchestrators.KindDatabase:
		if rid == "" {
			return notSupported("RestartDatabaseService", o)
		}
		return o.cluster.OpenSVCRestartDatabaseService(ref.server, node, rid)
	case orchestrators.KindApp:
		return o.cluster.OpenSVCRestartAppService(ref.app, node, rid)
	}
	return o.unsupportedOrchestrator.Restart(d, node, rid)
}

// Freeze and Unfreeze are the v3 instance freeze of a database; on the collector API (v2) they
// do nothing, as prov.go's today.
func (o *openSVCOrchestrator) Freeze(d ServiceDescription) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.unsupportedOrchestrator.Freeze(d)
	}
	return o.cluster.openSVCFreezeDatabaseService(o.cluster.serviceOf(d).server)
}

func (o *openSVCOrchestrator) Unfreeze(d ServiceDescription) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.unsupportedOrchestrator.Unfreeze(d)
	}
	return o.cluster.openSVCUnfreezeDatabaseService(o.cluster.serviceOf(d).server)
}

// openSVCNotSupported turns the OpenSVC API-version refusals into the interface's sentinel;
// the OpenSVC sentinels stay until their last direct caller goes (migration step 3).
func openSVCNotSupported(err error) error {
	if errors.Is(err, ErrOpenSVCAbortNotSupported) || errors.Is(err, ErrOpenSVCClearNotSupported) {
		return fmt.Errorf("%w: %w", ErrOrchestratorNotSupported, err)
	}
	return err
}

func (o *openSVCOrchestrator) Abort(d ServiceDescription) error {
	ref := o.cluster.serviceOf(d)
	switch d.Kind {
	case orchestrators.KindDatabase:
		return openSVCNotSupported(o.cluster.OpenSVCAbortDatabaseService(ref.server))
	case orchestrators.KindProxy:
		return openSVCNotSupported(o.cluster.OpenSVCAbortProxyService(ref.proxy))
	case orchestrators.KindApp:
		return openSVCNotSupported(o.cluster.OpenSVCAbortAppService(ref.app))
	}
	return o.unsupportedOrchestrator.Abort(d)
}

func (o *openSVCOrchestrator) ClearInstanceState(d ServiceDescription, node string) error {
	ref := o.cluster.serviceOf(d)
	switch d.Kind {
	case orchestrators.KindDatabase:
		return openSVCNotSupported(o.cluster.OpenSVCClearDatabaseInstanceState(ref.server, node))
	case orchestrators.KindProxy:
		return openSVCNotSupported(o.cluster.OpenSVCClearProxyInstanceState(ref.proxy, node))
	case orchestrators.KindApp:
		return openSVCNotSupported(o.cluster.OpenSVCClearAppInstanceState(ref.app, node))
	}
	return o.unsupportedOrchestrator.ClearInstanceState(d, node)
}

// Refresh: a database's image and pull policy (RefreshImage); its full re-render and push
// (OpenSVCUpdateDatabaseTemplate), live on the v3 API only (the collector API has no such call)
// or inert until its restart (the rolling upgrade's push); the v3 patch of container#db.command
// that removes the Galera bootstrap option (galeraCommandPatch; v2 keeps the option in a per-pod
// section, not covered, as at a start, #2350). An app's config maps (update-opensvc-config) or
// its whole definition. KeepImage is the restart rule of UpgradeDatabaseDeploymentOnStart
// (#1861): the image the service runs, read from its configuration.
func (o *openSVCOrchestrator) Refresh(d ServiceDescription, how Refresh) error {
	ref := o.cluster.serviceOf(d)
	switch d.Kind {
	case orchestrators.KindDatabase:
		server := ref.server
		switch how.Scope {
		case orchestrators.RefreshImage:
			return o.cluster.OpenSVCUpdateDatabaseServiceConfig(server, how.ForcePull)
		case orchestrators.RefreshBootstrapOption:
			svc := o.cluster.OpenSVCConnect()
			if o.cluster.Conf.ProvOpensvcUseCollectorAPI || !svc.IsV3() {
				return notSupported("RemoveDatabaseBootstrapOption", o)
			}
			return o.cluster.openSVCRemoveGaleraBootstrapCommandV3(svc, server)
		case orchestrators.RefreshDefinition:
			if how.Inert {
				return o.cluster.OpenSVCUpdateDatabaseTemplate(server)
			}
			svc := o.cluster.OpenSVCConnect()
			if !svc.IsV3() {
				return notSupported("RefreshDatabaseServiceDefinition", o)
			}
			if how.KeepImage {
				if img := o.cluster.openSVCCurrentDatabaseImage(server); img != "" && img != o.cluster.Conf.ProvDbImg {
					o.cluster.LogModulePrintf(o.cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
						"Restart keeps the image %s runs (%s), prov-db-image %s is for the rolling upgrade", server.URL, img, o.cluster.Conf.ProvDbImg)
					server.DeployImageOverride = img
					defer func() { server.DeployImageOverride = "" }()
				}
			}
			return o.cluster.OpenSVCUpdateDatabaseTemplate(server)
		}
	case orchestrators.KindApp:
		switch how.Scope {
		case orchestrators.RefreshConfig:
			return o.cluster.OpenSVCUpdateAppConfig(ref.app)
		case orchestrators.RefreshDefinition:
			return o.cluster.OpenSVCUpdateAppTemplate(ref.app)
		}
	}
	return o.unsupportedOrchestrator.Refresh(d, how)
}

// Definition renders the database template of the API version in use, without pushing it.
func (o *openSVCOrchestrator) Definition(d ServiceDescription) ([]byte, []byte, error) {
	if d.Kind != orchestrators.KindDatabase {
		return o.unsupportedOrchestrator.Definition(d)
	}
	server := o.cluster.serviceOf(d).server
	var rendered []byte
	var err error
	if svc := o.cluster.OpenSVCConnect(); svc.IsV3() {
		rendered, err = server.GenerateDBTemplateV3()
	} else {
		rendered, err = server.GenerateDBTemplateV2()
	}
	return nil, rendered, err
}

// Instances reads the instances of a service from the v3 daemon state; the v2 collector API
// does not tell.
func (o *openSVCOrchestrator) Instances(d ServiceDescription) ([]ServiceInstance, error) {
	svc := o.cluster.OpenSVCConnect()
	if !svc.IsV3() {
		return nil, notSupported("ServiceInstances", o)
	}
	states, err := svc.GetInstanceStatesV3(d.ServiceName)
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

// Resize moves a database's pg_cpu_quota on the PG slice, v3 only, when the cap lives on the
// slice (prov-db-docker-run-args-limit off).
func (o *openSVCOrchestrator) Resize(d ServiceDescription) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.unsupportedOrchestrator.Resize(d)
	}
	server := o.cluster.serviceOf(d).server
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

// Reload runs an app's task#reload on each node (reloadAppTask).
func (o *openSVCOrchestrator) Reload(d ServiceDescription) error {
	if d.Kind != orchestrators.KindApp {
		return o.unsupportedOrchestrator.Reload(d)
	}
	return o.cluster.reloadAppTask(o.cluster.serviceOf(d).app)
}

func (o *openSVCOrchestrator) ConfigKey(d ServiceDescription, key string) ([]byte, error) {
	if d.Kind != orchestrators.KindApp {
		return o.unsupportedOrchestrator.ConfigKey(d, key)
	}
	app := o.cluster.serviceOf(d).app
	svc := o.cluster.OpenSVCConnect()
	return svc.GetConfigKeyValueV3(o.cluster.Name, app.Name, key)
}

func (o *openSVCOrchestrator) SetConfigKey(d ServiceDescription, key string, value string) error {
	if d.Kind != orchestrators.KindApp {
		return o.unsupportedOrchestrator.SetConfigKey(d, key, value)
	}
	app := o.cluster.serviceOf(d).app
	svc := o.cluster.OpenSVCConnect()
	return svc.CreateConfigKeyValue(o.cluster.Name, app.Name, key, value)
}

// PrepareTestDatabase creates the jobs table the dbjobs container reads.
func (o *openSVCOrchestrator) PrepareTestDatabase(d ServiceDescription) error {
	return o.cluster.serviceOf(d).server.JobsCreateTable()
}

// WorkingNode: a database's working agent (openSVCRefreshWorkingAgent), a proxy's
// (openSVCRefreshProxyWorkingAgent, the RefreshProxyWorkingAgent of the proxies package).
func (o *openSVCOrchestrator) WorkingNode(d ServiceDescription) (string, error) {
	ref := o.cluster.serviceOf(d)
	switch d.Kind {
	case orchestrators.KindDatabase:
		if err := o.cluster.openSVCRefreshWorkingAgent(ref.server); err != nil {
			return "", err
		}
		return ref.server.GetWorkingAgent(), nil
	case orchestrators.KindProxy:
		if err := o.cluster.openSVCRefreshProxyWorkingAgent(ref.workingProxy); err != nil {
			return "", err
		}
		return ref.workingProxy.GetWorkingAgent(), nil
	}
	return o.unsupportedOrchestrator.WorkingNode(d)
}

// InstanceNodes reads the instances of an app service from the v3 daemon state; the v2
// collector API acts on the service as a whole.
func (o *openSVCOrchestrator) InstanceNodes(d ServiceDescription) ([]string, error) {
	if d.Kind != orchestrators.KindApp {
		return o.unsupportedOrchestrator.InstanceNodes(d)
	}
	svc := o.cluster.OpenSVCConnect()
	if !svc.IsV3() {
		return nil, notSupported("AppInstanceNodes", o)
	}
	return svc.GetServiceNodeFromStateV3(o.cluster.serviceOf(d).app.GetServiceName())
}

func (o *openSVCOrchestrator) RunningImage(d ServiceDescription) (string, error) {
	if d.Kind != orchestrators.KindDatabase {
		return o.unsupportedOrchestrator.RunningImage(d)
	}
	server := o.cluster.serviceOf(d).server
	img := o.cluster.openSVCCurrentDatabaseImage(server)
	if img == "" {
		return "", fmt.Errorf("image of %s unknown: the service configuration could not be read", server.URL)
	}
	return img, nil
}

func (o *openSVCOrchestrator) ConfigCurrent(d ServiceDescription) (bool, error) {
	if d.Kind != orchestrators.KindApp {
		return o.unsupportedOrchestrator.ConfigCurrent(d)
	}
	return o.cluster.OpenSVCAppConfigCurrent(o.cluster.serviceOf(d).app)
}

// ArmResourceCap arms the pg update of a database's PG slice (ArmOpenSVCPGCap).
func (o *openSVCOrchestrator) ArmResourceCap(d ServiceDescription) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.unsupportedOrchestrator.ArmResourceCap(d)
	}
	o.cluster.serviceOf(d).server.ArmOpenSVCPGCap()
	return nil
}

// ApplyResourceCap runs the armed pg update (and a database's cap reconciliation), off the tick.
func (o *openSVCOrchestrator) ApplyResourceCap(d ServiceDescription) error {
	ref := o.cluster.serviceOf(d)
	switch d.Kind {
	case orchestrators.KindDatabase:
		ref.server.ApplyOpenSVCPGCapIfPending()
		return nil
	case orchestrators.KindApp:
		ref.app.ApplyOpenSVCPGCapIfPending()
		return nil
	}
	return o.unsupportedOrchestrator.ApplyResourceCap(d)
}

func (o *openSVCOrchestrator) ResourceCap(d ServiceDescription) (int, int, error) {
	if d.Kind != orchestrators.KindApp {
		return o.unsupportedOrchestrator.ResourceCap(d)
	}
	return o.cluster.openSVCAppResourceCap(o.cluster.serviceOf(d).app)
}

func (o *openSVCOrchestrator) ProvisionRoutes(d ServiceDescription) error {
	return o.cluster.OpenSVCProvisionRoute(o.cluster.serviceOf(d).app)
}

func (o *openSVCOrchestrator) WithdrawRoutes(d ServiceDescription) error {
	return o.cluster.withdrawGatewayRoutes(o.cluster.serviceOf(d).app)
}

// WithdrawDropped withdraws the app's gateway routes and the managed CNAMEs of its routes
// (curepipe 2026-10-02: a dropped app kept its HAProxy fragment and its CNAME).
func (o *openSVCOrchestrator) WithdrawDropped(d ServiceDescription, appcnf *config.AppConfig) error {
	cluster := o.cluster
	app := cluster.serviceOf(d).app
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

// DatabaseResizer is the live pg update of the container cgroup.
func (o *openSVCOrchestrator) DatabaseResizer() (ResourceResizer, error) {
	return openSVCResizer{o.cluster}, nil
}

// RunsJobsContainer: the jobs container of a docker or podman service.
func (o *openSVCOrchestrator) RunsJobsContainer() bool {
	return o.cluster.Conf.ProvType == "docker" || o.cluster.Conf.ProvType == "podman"
}

// Domain: <namespace>.svc.<prov-orchestrator-cluster> with prov-net-cni.
func (o *openSVCOrchestrator) Domain(n NamespaceDescription) (string, error) {
	if !o.cluster.Conf.ProvNetCNI {
		return "", notSupported("ServiceDomain", o)
	}
	return "." + n.Name + ".svc." + o.cluster.Conf.ProvOrchestratorCluster, nil
}

// Secrets: the cluster's env secret (openSVCStore), or system/sec/repman reached through this
// cluster's agent for the server level (n.Plugin), whose namespace is the server level's own.
func (o *openSVCOrchestrator) Secrets(n NamespaceDescription) (credstore.StoreWriter, error) {
	if n.Plugin == "" {
		return o.cluster.openSVCStore(), nil
	}
	if n.Plugin != config.ConstSecretKvPluginOpenSVC {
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

// RemoveNamespace removes the cluster's env secret (OpenSVCUnprovisionSecret).
func (o *openSVCOrchestrator) RemoveNamespace(NamespaceDescription) error {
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
		LogModule: func(module int, level string, format string, args ...interface{}) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, module, level, format, args...)
		},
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

// OpenSVCCreateAppVariableMaps creates the app's sec and cfg objects and writes its keys.
func (cluster *Cluster) OpenSVCCreateAppVariableMaps(agent string, app *App) error {
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		return osvcbackend.ErrMapsCollectorAPI
	}
	b := cluster.openSVCBackend()
	return b.PushAppMaps(cluster.openSVCAppMaps(agent, app), cluster.reportOrchestratorSecret)
}

func (cluster *Cluster) OpenSVCPushAppVariableMaps(app *App) error {
	// a monitor-only app has no config or secret object of ours: creating them would write
	// into the namespace of a service that is not ours
	if err := cluster.refuseMonitorOnlyApp(app); err != nil {
		return err
	}
	// Agent is used only for the object-creation step (CreateSecret/CreateConfig).
	// On V3 the agent argument is ignored entirely; on V2 it becomes the o-node
	// header, with an empty string falling back to "ANY". Key-value writes always
	// use ANY. So we try to resolve the agent but do not block on failure.
	agentName := ""
	if agent, err := cluster.OpenSVCFoundAppAgent(app); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn,
			"Could not resolve agent for app %q (configured agents: %s): %v — proceeding with agent=ANY",
			app.Name, cluster.GetAppAgents(app.AppConfig), err)
	} else {
		agentName = agent.Node_name
	}
	if err := cluster.OpenSVCCreateAppVariableMaps(agentName, app); err != nil {
		return err
	}
	// the rendering the maps were pushed from, recorded in the app's config object
	return cluster.openSVCBackend().MarkAppMaps(cluster.Name, app.Name, cluster.appMapsDigest(app))
}

// OpenSVCAppConfigCurrent: the app's config object holds the marker of what repman renders now.
func (cluster *Cluster) OpenSVCAppConfigCurrent(app *App) (bool, error) {
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		return false, ErrOrchestratorNotSupported
	}
	b := cluster.openSVCBackend()
	return b.AppMapsCurrent(cluster.Name, app.Name, cluster.appMapsDigest(app))
}

// OpenSVCUpdateAppConfig is update-opensvc-config: it pushes the app's config/secret maps,
// then refreshes the definition of a provisioned app (the backend's RefreshAppConfig): on v3 in
// place, on v2 its environment keywords (#2282).
func (cluster *Cluster) OpenSVCUpdateAppConfig(app *App) error {
	if err := cluster.OpenSVCPushAppVariableMaps(app); err != nil {
		return err
	}
	return cluster.openSVCBackend().RefreshAppConfig(osvcbackend.AppConfigRefresh{
		ServiceName: app.ServiceName,
		Agent:       app.Agent,
		ProvType:    cluster.Conf.ProvType,
		Render:      func() (osvcbackend.Sections, error) { return cluster.OpenSVCGetAppTemplateSectionMap(app) },
		Refresh:     func() error { return cluster.OpenSVCUpdateAppTemplate(app) },
	})
}

// openSVCResizeAppDisk moves each volume of the app that follows its disk to gb (the backend's
// ResizeAppDisk); a volume the orchestrator does not shrink is errAppDiskStaysAbove.
func (cluster *Cluster) openSVCResizeAppDisk(app *App, gb int) (bool, error) {
	applied, above, err := cluster.openSVCBackend().ResizeAppDisk(app.ServiceName, appDiskVolumes(app), gb, app.Name)
	if err != nil {
		return false, err
	}
	if above {
		return false, errAppDiskStaysAbove
	}
	return applied, nil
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

// appPGCapMaxAttempts bounds the retries of the pg update after start (F4: nothing is
// retried to infinity): past it the cookie is dropped and APPERR011 says the cap is not on
// the slice until the next start or resize.
const appPGCapMaxAttempts = 5

// ApplyOpenSVCPGCapIfPending runs the armed pg update on the nodes of the app, off the
// refresh (one at a time), and keeps the cookie until they took it, at most
// appPGCapMaxAttempts times.
func (app *App) ApplyOpenSVCPGCapIfPending() {
	if !app.hasCookie(appCookiePGCapPending) || !app.pgCapInFlight.CompareAndSwap(false, true) {
		return
	}
	cluster := app.ClusterGroup
	go func() {
		defer app.pgCapInFlight.Store(false)
		defer func() {
			if r := recover(); r != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlErr, "App %s: pg update after start panicked: %v", app.Name, r)
			}
		}()
		b := cluster.openSVCBackend()
		if !b.Svc.IsV3() {
			app.delCookie(appCookiePGCapPending)
			return
		}
		nodes, anyNode := appInstanceNodes(app)
		err := appOnNodes(nodes, anyNode, func(node string) error { return b.PGUpdateInstance(node, app.ServiceName) })
		if err != nil {
			if n := app.pgCapAttempts.Add(1); n >= appPGCapMaxAttempts {
				app.pgCapAttempts.Store(0)
				app.delCookie(appCookiePGCapPending)
				app.setLiveResizeError(fmt.Sprintf("container cap not applied on the PG slice after start (%d attempts): %s", n, err))
				return
			}
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn, "App %s: pg update after start failed, retried next refresh: %s", app.Name, err)
			return
		}
		app.pgCapAttempts.Store(0)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlInfo,
			"App %s: container cap applied on the PG slice after start (om %s instance pg update)", app.Name, app.ServiceName)
		app.delCookie(appCookiePGCapPending)
	}()
}

// openSVCResizeApp moves the app's container cap live: the pg keywords of its plan in the
// service DEFAULT section, then a pg update on each node (the database primitive). False
// with no error when no live path exists: OpenSVC v2, or the docker run_args cap binds.
func (cluster *Cluster) openSVCResizeApp(app *App) (bool, error) {
	b := cluster.openSVCBackend()
	if !b.Svc.IsV3() || cluster.Conf.ProvOpensvcUseCollectorAPI {
		return false, nil
	}
	if cluster.Conf.ProvDBDockerRunArgsLimit {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlInfo,
			"App %s: the container cap is the docker --memory/--cpus of run_args (prov-db-docker-run-args-limit), moved by the reprovision only", app.Name)
		return false, nil
	}
	kv := cluster.appPGKeywords(app)
	if len(kv) == 0 {
		return false, fmt.Errorf("no memory or cores in the plan of %s", app.Name)
	}
	nodes, anyNode := appInstanceNodes(app)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlInfo,
		"App %s: container cap pg_mem_limit=%s pg_cpu_quota=%s written to %s, applying with om %s instance pg update --node %s",
		app.Name, kv["pg_mem_limit"], kv["pg_cpu_quota"], app.ServiceName, app.ServiceName, strings.Join(nodes, ","))
	if !anyNode {
		if err := cluster.openSVCApplyServicePGKeywords(app.ServiceName, nodes, kv); err != nil {
			return false, err
		}
		return true, nil
	}
	// a failover app on an unknown node: the keywords once, the pg update where it runs
	ns, kind, svcname, err := cluster.openSVCWriteObjectKeywords(app.ServiceName, "DEFAULT", kv)
	if err != nil {
		return false, err
	}
	if err := appOnNodes(nodes, true, func(node string) error {
		return b.SettleAndPGUpdate(ns, kind, svcname, node)
	}); err != nil {
		return false, err
	}
	return true, nil
}

// reloadAppConfiguration makes the running app take its new plan: the configurator files
// rendered again and pushed with the app's keys, then task#reload on each node once the
// node loaded the new keys.
func (cluster *Cluster) reloadAppConfiguration(app *App) error {
	// any configurator type, not only a database engine (isDatabaseEngineApp): a php app's
	// files follow its plan too
	hasConfigurator := app.ConfiguratorType() != ""
	if !hasConfigurator && appReloadCommand(app) == "" {
		return nil // nothing in the app follows its size
	}
	b := cluster.openSVCBackend()
	nodes, anyNode := appInstanceNodes(app)
	if hasConfigurator {
		if err := cluster.OpenSVCPushAppVariableMaps(app); err != nil {
			return fmt.Errorf("configuration not pushed: %w", err)
		}
		if b.Svc.IsV3() {
			if err := appOnNodes(nodes, anyNode, func(node string) error {
				return b.WaitAppConfigSettled(node, cluster.Name, app.Name)
			}); err != nil {
				return fmt.Errorf("configuration not loaded: %w", err)
			}
		}
	}
	if err := cluster.reloadAppTask(app); err != nil {
		if errors.Is(err, ErrAppNoReload) || errors.Is(err, ErrAppNoReloadTask) {
			// the new configuration applies at its next start
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn, "App %s: %s: the new configuration applies at its next start", app.Name, err)
			return nil
		}
		return err
	}
	return nil
}

// reloadAppTask runs the app's task#reload (its template's APP_RELOAD_COMMAND) on each node:
// the last step of a live resize (reloadAppConfiguration) and the operator's Reload
// (ReloadAppService). ErrAppNoReload, ErrAppNoReloadTask: nothing to run.
func (cluster *Cluster) reloadAppTask(app *App) error {
	if appReloadCommand(app) == "" {
		return ErrAppNoReload
	}
	b := cluster.openSVCBackend()
	if !b.HasSection(app.ServiceName, appReloadTask) {
		return ErrAppNoReloadTask
	}
	nodes, anyNode := appInstanceNodes(app)
	return appOnNodes(nodes, anyNode, func(node string) error {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlInfo,
			"App %s: reloading with om %s instance run --rid %s --node %s", app.Name, app.ServiceName, appReloadTask, node)
		return b.RunTask(cluster.Name, app.ServiceName, node, appReloadTask)
	})
}

// openSVCAppResourceCap is the cap the app's service runs under as its definition on the v3
// agent says (appCapInForce; the backend's AppResourceCap).
func (cluster *Cluster) openSVCAppResourceCap(app *App) (memMB int, cpuPct int, err error) {
	parts := strings.SplitN(app.ServiceName, "/", 3)
	if cluster.Conf.ProvOpensvcUseCollectorAPI || len(parts) != 3 {
		return 0, 0, errAppCapNotRead
	}
	return cluster.openSVCBackend().AppResourceCap(app.ServiceName)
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

// openSVCEnsureSensorPrerequisites makes sure the namespace can run the sensor sidecar (the
// backend's EnsureSensorPrerequisites), when the system resources are monitored.
func (cluster *Cluster) openSVCEnsureSensorPrerequisites(svc opensvc.Collector) error {
	if !cluster.Conf.MonitoringSystemResources {
		return nil
	}
	return cluster.openSVCBackendWith(svc).EnsureSensorPrerequisites(osvcbackend.SensorPrerequisites{
		Namespace: cluster.Name,
		APIKey:    cluster.GetSystemAPIKey(),
		ScriptKey: appJobScriptKey(),
		Script:    func() ([]byte, error) { return share.EmbededDbModuleFS.ReadFile("scripts/app_job.sh") },
	})
}

// openSVCEnsureSensorPrerequisitesLogged runs openSVCEnsureSensorPrerequisites before a
// definition refresh; a failure is reported and the refresh goes on, as at provision.
func (cluster *Cluster) openSVCEnsureSensorPrerequisitesLogged(svc opensvc.Collector, serviceName string) {
	if err := cluster.openSVCEnsureSensorPrerequisites(svc); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn,
			"Sensor prerequisites of %s not published: %s", serviceName, err)
	}
}

// openSVCEnsureAppNamespaceEnv makes sure the namespace env objects exist and tell where
// replication-manager is (the backend's EnsureAppNamespaceEnv).
func (cluster *Cluster) openSVCEnsureAppNamespaceEnv(svc opensvc.Collector, agent string) {
	cluster.openSVCBackendWith(svc).EnsureAppNamespaceEnv(cluster.Name, agent, cluster.Conf.MonitorAPIURL())
}

// openSVCPublishJobsKey publishes the cluster's jobs key (GetJobsKey) as env/JOBS_API_KEY (the
// backend's PublishJobsKey).
func (cluster *Cluster) openSVCPublishJobsKey(svc opensvc.Collector) error {
	return cluster.openSVCBackendWith(svc).PublishJobsKey(cluster.Name, cluster.GetJobsKey())
}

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

// OpenSVCProvisionDatabaseV1 provisions the server through the collector API (the backend's
// ProvisionDatabaseV1).
func (cluster *Cluster) OpenSVCProvisionDatabaseV1(s *ServerMonitor, svc opensvc.Collector, agent opensvc.Host) error {
	return cluster.openSVCBackendWith(svc).ProvisionDatabaseV1(s.ServiceName, agent.Node_id, func() (string, error) {
		return s.GenerateDBTemplate(svc, []string{s.Host}, []string{s.Port}, []opensvc.Host{agent}, s.ServiceName, agent.Node_name)
	})
}

// openSVCScrapeComputeSensors measures every app and proxy of the cluster from the om3 pg
// metrics of their agents (the backend's ScrapeComputeSensors) and records the reading through
// IngestAppConsumedAPU (the same path the sidecar sensor pushed to). Runs every 10 ticks. Off
// switch: monitoring-system-resources.
func (cluster *Cluster) openSVCScrapeComputeSensors() {
	if cluster.resources == nil || !cluster.Conf.MonitoringSystemResources {
		return
	}
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		return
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
	if len(units) == 0 {
		return
	}
	cluster.openSVCBackend().ScrapeComputeSensors(units, cluster.Conf.ProvHost, func(u osvcbackend.ComputeUnit, start, end time.Time, memBytes int64, cores float64) {
		cluster.IngestAppConsumedAPU(of[u.ID].kind, of[u.ID].name, start, end, memBytes, cores, 0)
	})
}

// Where a service runs, as the agent says (the backend's placement.go).

// openSVCServiceNodes reads the live service's DEFAULT.nodes (the backend's ServiceNodes).
func (cluster *Cluster) openSVCServiceNodes(svc opensvc.Collector, serviceName string) ([]string, error) {
	return cluster.openSVCBackendWith(svc).ServiceNodes(serviceName)
}

// Uprovision and Provision run the OpenSVC unprovision and provision of the server, one
// provisioning operation of the cluster at a time (#1769).
func (server *ServerMonitor) Uprovision() {
	cluster := server.ClusterGroup
	// one provisioning operation of the cluster at a time (#1769)
	cluster.provisioningMutex.Lock()
	defer cluster.provisioningMutex.Unlock()
	if err := cluster.OpenSVCUnprovisionDatabaseService(server); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not unprovision database service %s: %s", server.ServiceName, err)
	}
}
func (server *ServerMonitor) Provision() {
	cluster := server.ClusterGroup
	// one provisioning operation of the cluster at a time (#1769); the result is returned now
	// (design 2.2): sent on the old shared channel with no reader, it blocked this goroutine
	cluster.provisioningMutex.Lock()
	defer cluster.provisioningMutex.Unlock()
	if err := cluster.OpenSVCProvisionDatabaseService(server); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not provision database service %s: %s", server.ServiceName, err)
	}
}

// openSVCRefreshWorkingAgent sets the server's working agent to the node the daemon runs its
// service on (GetWorkingOrchestratorNode): its agent when the service runs there.
func (cluster *Cluster) openSVCRefreshWorkingAgent(server *ServerMonitor) error {
	agents, err := cluster.openSVCBackend().RunningNodes(server.ServiceName)
	if err != nil {
		return err
	}
	server.workingAgentMu.Lock()
	defer server.workingAgentMu.Unlock()
	if !slices.Contains(agents, server.Agent) {
		server.WorkingAgent = agents[0]
	} else {
		server.WorkingAgent = server.Agent
	}
	return nil
}

// openSVCRefreshProxyWorkingAgent sets the proxy's working agent to the node the daemon runs
// its service on (GetWorkingOrchestratorNode).
func (cluster *Cluster) openSVCRefreshProxyWorkingAgent(proxy workingAgentProxy) error {
	agents, err := cluster.openSVCBackend().RunningNodes(cluster.Name + "/svc/" + proxy.GetName())
	if err != nil {
		return err
	}
	if !slices.Contains(agents, proxy.GetAgent()) {
		proxy.SetWorkingAgent(agents[0])
	} else {
		proxy.SetWorkingAgent(proxy.GetAgent())
	}
	return nil
}

const defaultOpenSVCPoolInfoCacheTTL = 5 * time.Minute

func (cluster *Cluster) GetGottyServer(srv string, rid string, agent string) (string, string, string) {
	return cluster.openSVCBackend().Terminal(srv, rid, agent)
}

func (cluster *Cluster) OpenSVCGetNodes() ([]Agent, error) {
	agents, err := cluster.openSVCBackend().Nodes()
	// the agent answered (an empty list included): the nodes can be initialised
	cluster.CanInitNodes = err == nil || errors.Is(err, errOpenSVCNoNodes)
	return agents, err
}

func (cluster *Cluster) OpenSVCGetPoolList() ([]string, error) {
	pools, err := cluster.OpenSVCGetPoolInfoList()
	if err != nil {
		return nil, err
	}

	names := make([]string, 0, len(pools))
	for _, pool := range pools {
		if pool.Name == "" {
			continue
		}
		names = append(names, pool.Name)
	}

	return names, nil
}

func (cluster *Cluster) OpenSVCGetPoolInfoList() ([]opensvc.PoolInfo, error) {
	return cluster.openSVCGetPoolInfoList(defaultOpenSVCPoolInfoCacheTTL, false)
}

func (cluster *Cluster) OpenSVCGetPoolInfoListFresh() ([]opensvc.PoolInfo, error) {
	return cluster.openSVCGetPoolInfoList(defaultOpenSVCPoolInfoCacheTTL, true)
}

func cloneOpenSVCPoolInfoList(pools []opensvc.PoolInfo) []opensvc.PoolInfo {
	if len(pools) == 0 {
		return nil
	}

	cloned := make([]opensvc.PoolInfo, len(pools))
	for i, p := range pools {
		caps := make([]string, len(p.Capabilities))
		copy(caps, p.Capabilities)
		p.Capabilities = caps
		cloned[i] = p
	}
	return cloned
}

func (cluster *Cluster) openSVCGetPoolInfoList(ttl time.Duration, forceRefresh bool) ([]opensvc.PoolInfo, error) {
	if !forceRefresh && ttl > 0 {
		cluster.opensvcPoolInfoCacheMu.RLock()
		cacheFresh := !cluster.opensvcPoolInfoCacheAt.IsZero() && time.Since(cluster.opensvcPoolInfoCacheAt) < ttl
		if cacheFresh {
			cached := cloneOpenSVCPoolInfoList(cluster.opensvcPoolInfoCache)
			cluster.opensvcPoolInfoCacheMu.RUnlock()
			return cached, nil
		}
		cluster.opensvcPoolInfoCacheMu.RUnlock()
	}

	// Multiple goroutines may reach here concurrently after the read-lock window.
	// The last writer wins; results are deterministic, so this is benign for a long TTL.
	svc := cluster.OpenSVCConnect()
	pools, err := svc.GetPoolInfoList()
	if err != nil {
		return nil, err
	}

	cluster.opensvcPoolInfoCacheMu.Lock()
	cluster.opensvcPoolInfoCache = cloneOpenSVCPoolInfoList(pools)
	cluster.opensvcPoolInfoCacheAt = time.Now()
	cluster.opensvcPoolInfoCacheMu.Unlock()

	return cloneOpenSVCPoolInfoList(pools), nil
}

// OpenSVCCreateMaps creates the cluster's namespace on the agent (the backend's CreateNamespace):
// its env secret, the password seeds through the store writer, the sensor's API key, its env
// config with the monitor's login and URL and the cluster's name.
func (cluster *Cluster) OpenSVCCreateMaps(agent string) error {
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		return errors.New("No support of Maps in Collector API")
	}
	b := cluster.openSVCBackend()
	return b.CreateNamespace(cluster.openSVCNamespace(agent), func() map[string]error {
		// the password seeds go through the store writer, the single writer of these keys
		// (#2356): a direct write first left the queue nothing to save, so a reprovision lost
		// <KEY>_OLD
		return cluster.seedOrchestratorPasswords(b.Svc)
	})
}

// OpenSVCSeviceStatus 0 not provision , 1 prov and up ,2 on error error
func (cluster *Cluster) GetOpenSVCSeviceStatus() (int, error) {

	svc := cluster.OpenSVCConnect()
	srvStatus, err := svc.GetServiceStatus(cluster.GetName())
	if err != nil {
		return 0, err
	}
	return srvStatus, nil
}

func (cluster *Cluster) OpenSVCUnprovisionSecret() {
	if err := cluster.openSVCBackend().RemoveNamespace(cluster.openSVCNamespace("")); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not unprovision the cluster's secret and config:  %s ", err)
	}
}

func (cluster *Cluster) ReloadOpenSVCDaemonNodeStats() error {
	if cluster.GetOrchestrator() == config.ConstOrchestratorOpenSVC {
		svc := cluster.OpenSVCConnect()
		stats, err := svc.GetDaemonNodeStats()
		if err != nil {
			return err
		}

		cluster.OpenSVCStats.Swap(stats)
	}
	return nil
}

// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

func (cluster *Cluster) OpenSVCUnprovisionAppService(app *App) error {
	if err := cluster.refuseMonitorOnlyApp(app); err != nil {
		return err
	}
	d := cluster.describeOpenSVCApp(app)
	d.App.Volumes = app.GetVolumes(true)
	return cluster.openSVCBackend().Unprovision(d, cluster.openSVCAppHandle(app))
}

func (cluster *Cluster) OpenSVCStopAppService(app *App, node string) error {
	if err := cluster.refuseMonitorOnlyApp(app); err != nil {
		return err
	}
	return cluster.openSVCBackend().Stop(cluster.describeOpenSVCApp(app), cluster.openSVCAppHandle(app), node)
}

func (cluster *Cluster) OpenSVCStartAppService(app *App, node string) error {
	if err := cluster.refuseMonitorOnlyApp(app); err != nil {
		return err
	}
	return cluster.openSVCBackend().Start(cluster.describeOpenSVCApp(app), cluster.openSVCAppHandle(app), node)
}

// OpenSVCUpdateAppTemplate regenerates the service definition of an app and pushes it to
// OpenSVC in place (UpdateObjectV3), as OpenSVCUpdateDatabaseTemplate does for a database
// server before a rolling restart: a changed mount, environment or container reaches the
// live object without a reprovisioning, the next restart runs the new definition. Returns
// once the node has loaded it (#1792).
func (cluster *Cluster) OpenSVCUpdateAppTemplate(app *App) error {
	// a monitor-only app's service is not ours: replacing its definition with our template
	// would break it (it was written by hand, with containers our template does not have)
	if err := cluster.refuseMonitorOnlyApp(app); err != nil {
		return err
	}
	svc := cluster.OpenSVCConnect()
	if !svc.IsV3() {
		return fmt.Errorf("the service definition update requires the OpenSVC v3 API")
	}
	// the refreshed definition carries the sensor sidecar, whose keys only the
	// provisioning published: lapasse/phpmyadmin (sagacita, 2026-10-09) got a sidecar
	// without SENSOR_API_KEY nor its APP_JOB_SCRIPT key and the instance ended warn (#1944)
	cluster.openSVCEnsureSensorPrerequisitesLogged(svc, app.ServiceName)
	res, err := cluster.OpenSVCGetAppTemplateV3(app)
	if err != nil {
		return err
	}
	// pushed in place, returned once the node loaded it; its volume objects follow the sizes it
	// declares (the backend's PushDefinition)
	d := cluster.describeOpenSVCApp(app)
	d.ServiceName, d.Placement.Agent = app.ServiceName, app.Agent // the object the template was rendered for
	return cluster.openSVCBackendWith(svc).PushDefinition(d, res, app.Name, app.GetId(), false,
		func() { app.TemplateMD5 = misc.GetMD5HashFromBytes(res) })
}

// OpenSVCRestartAppService restarts an app: on OpenSVC v3, its definition refreshed first (like
// the database rolling restart), then the instance on node when one is given (#2223), else every
// instance, which the orchestrator restarts one at a time.
func (cluster *Cluster) OpenSVCRestartAppService(app *App, node string, rid string) error {
	if err := cluster.refuseMonitorOnlyApp(app); err != nil {
		return err
	}
	if err := ValidateAppRestartRid(rid); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "App restart validation failed: %s", err)
		return err
	}
	b := cluster.openSVCBackend()
	if b.Svc.IsV3() {
		if err := cluster.OpenSVCUpdateAppTemplate(app); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "App %s restarts on its current definition, the refresh failed: %s", app.Name, err)
		}
	}
	return b.Restart(cluster.describeOpenSVCApp(app), cluster.openSVCAppHandle(app), node, rid)
}

func (cluster *Cluster) OpenSVCAbortAppService(app *App) error {
	if err := cluster.refuseMonitorOnlyApp(app); err != nil {
		return err
	}
	return cluster.openSVCBackend().Abort(cluster.describeOpenSVCApp(app))
}

func (cluster *Cluster) OpenSVCClearAppInstanceState(app *App, node string) error {
	if err := cluster.refuseMonitorOnlyApp(app); err != nil {
		return err
	}
	return cluster.openSVCBackend().ClearInstanceState(cluster.describeOpenSVCApp(app), node)
}

func (cluster *Cluster) OpenSVCProvisionAppV3(app *App, svc opensvc.Collector, agent opensvc.Host) error {
	if err := validateAppVolumeSizes(app); err != nil {
		return err
	}

	// a database engine app that is a monitored server brings the cluster its credential
	cluster.adoptEngineAppCredential(app)
	err := cluster.OpenSVCCreateAppVariableMaps(agent.Node_name, app)
	if err != nil {
		return err
	}
	cluster.openSVCEnsureAppNamespaceEnv(svc, agent.Node_name)
	if err := cluster.openSVCEnsureSensorPrerequisites(svc); err != nil {
		// The sidecar is monitoring, never a reason to refuse the app: log and go on, a
		// later provision publishes what is missing.
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "App %s sensor prerequisites not published: %s", app.Name, err)
	}

	res, err := cluster.OpenSVCGetAppTemplateV3(app)
	if err != nil {
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "%s", templateForLog(string(res)))

	templatefile := filepath.Join(app.Datadir, "opensvc_template.ini")
	if err := os.WriteFile(templatefile, res, 0600); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "Failed to write template file %s: %s", templatefile, err)
	}

	app.TemplateMD5Prov = misc.GetMD5HashFromBytes(res)
	app.TemplateMD5 = app.TemplateMD5Prov

	// the creation waits out an orchestration in progress (the backend's CreateAndProvision)
	d := cluster.describeOpenSVCApp(app)
	d.ServiceName, d.Placement.Agent = app.ServiceName, app.Agent // the object the template was rendered for
	return cluster.openSVCBackendWith(svc).CreateAndProvision(d, res)
}

func (cluster *Cluster) OpenSVCProvisionAppService(app *App) error {
	svc := cluster.OpenSVCConnect()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlDbg, "Provisioning app %s on OpenSVC", app.GetId())
	agent, err := cluster.OpenSVCFoundAppAgent(app)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not find app agent:  %s ", err)
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlDbg, "Found app agent %s. Creating maps", agent.Node_name)

	// Database auto-create (#1870): the schema and the user exist before the service runs;
	// a refusal (foreign schema or user) aborts the provision.
	if err := cluster.ProvisionAppDatabase(app); err != nil {
		return err
	}
	// API token (#2158): renewed before the variables are pushed when close to expiry; a
	// failure keeps the current token (still valid) and the provision goes on.
	if _, err := cluster.RenewAppAPIToken(app); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn, "App %s: API token not renewed: %s", app.Name, err)
	}

	if !cluster.Conf.ProvOpensvcUseCollectorAPI && svc.IsV3() {
		err = cluster.OpenSVCProvisionAppV3(app, svc, agent)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not provision app:  %s ", err)
			return err
		}
		if err = cluster.OpenSVCProvisionRoute(app); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr,
				"App %s service provisioned but route publication failed: %s — retry via update-routes when DNS and gateway are ready", app.GetId(), err)
		}
		// om3 applies the pg keywords on a pg update only: armed here like after a start,
		// or a new app runs uncapped until its first restart
		app.ArmOpenSVCPGCap()
		return nil
	}

	if err := validateAppVolumeSizes(app); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not provision app: %s", err)
		return err
	}

	err = cluster.OpenSVCCreateAppVariableMaps(agent.Node_name, app)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not create maps:  %s ", err)
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlDbg, "Getting app template %s for OpenSVC", app.GetId())

	res, err := cluster.OpenSVCGetAppTemplateV2(app)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not get app template:  %s ", err)
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlDbg, "Creating app template %s on OpenSVC", app.GetId())

	templatefile := filepath.Join(app.Datadir, "opensvc_template.json")
	_ = os.WriteFile(templatefile, res, 0644)

	app.TemplateMD5Prov = misc.GetMD5HashFromBytes(res)
	app.TemplateMD5 = app.TemplateMD5Prov

	err = svc.CreateTemplateV2(cluster.Name, app.ServiceName, app.Agent, res)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not create app template:  %s ", err)
		return err
	}
	if err = cluster.OpenSVCProvisionRoute(app); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr,
			"App %s service provisioned but route publication failed: %s — retry via update-routes when DNS and gateway are ready", app.GetId(), err)
	}
	app.ArmOpenSVCPGCap()
	return nil
}

func (cluster *Cluster) OpenSVCFoundAppAgent(app *App) (opensvc.Host, error) {
	svc := cluster.OpenSVCConnect()
	svc.ProvAppAgents = cluster.GetAppAgents(app.AppConfig)

	agents, err := svc.GetNodes()
	if err != nil {
		cluster.SetState("ERR00082", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00082"], err), ErrFrom: "TOPO"})
	}
	var clusteragents []opensvc.Host
	var agent opensvc.Host
	for _, node := range agents {
		if strings.Contains(svc.ProvAppAgents, node.Node_name) {
			clusteragents = append(clusteragents, node)
		}
	}
	if len(clusteragents) == 0 {
		return agent, errors.New("Indice not found in apps agent list")
	}
	for i, srv := range cluster.Apps {
		if srv.GetId() == app.GetId() {
			return clusteragents[i%len(clusteragents)], nil
		}
	}
	return agent, errors.New("Indice not found in apps agent list")
}

func (cluster *Cluster) FoundAllAppAgents(app *App) ([]opensvc.Host, error) {
	svc := cluster.OpenSVCConnect()
	svc.ProvAppAgents = cluster.GetAppAgents(app.AppConfig)

	agents, err := svc.GetNodes()
	if err != nil {
		cluster.SetState("ERR00082", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00082"], err), ErrFrom: "TOPO"})
	}
	var clusteragents []opensvc.Host
	for _, node := range agents {
		if strings.Contains(svc.ProvAppAgents, node.Node_name) {
			clusteragents = append(clusteragents, node)
		}
	}
	if len(clusteragents) == 0 {
		return nil, errors.New("Indice not found in apps agent list")
	}

	return clusteragents, nil
}

func (cluster *Cluster) GetDatabaseServiceConfig(s *ServerMonitor) []byte {
	agent, err := cluster.OpenSVCFoundDatabaseAgent(s)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can't OpenSVCFoundDatabaseAgent in service config %s", err)
		return []byte("")
	}
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		svc := cluster.OpenSVCConnect()
		res, err := s.GenerateDBTemplate(svc, []string{s.Host}, []string{s.Port}, []opensvc.Host{agent}, s.Id, agent.Node_name)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can't create OpenSVC config template %s", err)
			return []byte("")
		}
		return []byte(res)
	} else {
		res, err := s.GenerateDBTemplateV2()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can't create OpenSVC config template  %s", err)
			return []byte("")
		}
		return res
	}
}

func (cluster *Cluster) OpenSVCProvisionDatabaseV2(s *ServerMonitor, svc opensvc.Collector, agent opensvc.Host) error {
	err := cluster.OpenSVCCreateMaps(s.Agent)
	if err != nil {
		return err
	}
	if err := cluster.openSVCPublishJobsKey(svc); err != nil {
		return err
	}
	res, err := s.GenerateDBTemplateV2()
	if err != nil {
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "%s", templateForLog(string(res)))
	err = svc.CreateTemplateV2(cluster.Name, s.ServiceName, s.Agent, res)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not provision database:  %s ", err)
	}

	return nil
}

func (cluster *Cluster) OpenSVCProvisionDatabaseV3(s *ServerMonitor, svc opensvc.Collector, agent opensvc.Host) error {
	err := cluster.OpenSVCCreateMaps(s.Agent)
	if err != nil {
		return err
	}
	if err := cluster.openSVCPublishJobsKey(svc); err != nil {
		return err
	}
	res, err := s.GenerateDBTemplateV3()
	if err != nil {
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "%s", templateForLog(string(res)))
	// a failover service is started after its provision (the backend's CreateAndProvision)
	d := cluster.describeServiceIdentity(s)
	d.Placement.Failover = cluster.dbFailoverPlacement()
	return cluster.openSVCBackendWith(svc).CreateAndProvision(d, res)
}

// OpenSVCUpdateDatabaseTemplate regenerates the service config for a single
// server and pushes it to OpenSVC via UpdateObjectV3.  It does not trigger
// provisioning or wait for the service to start — safe to run on a live node.
func (cluster *Cluster) OpenSVCUpdateDatabaseTemplate(s *ServerMonitor) error {
	svc := cluster.OpenSVCConnect()
	if !svc.IsV3() {
		return fmt.Errorf("update-opensvc-template requires OpenSVC v3 API")
	}
	// the refreshed definition maps the sensor keys; a namespace provisioned before
	// the sensor existed has none of them (#1944)
	cluster.openSVCEnsureSensorPrerequisitesLogged(svc, s.ServiceName)
	// the refreshed jobs volume maps JOBS_API_KEY: published before, never a definition
	// naming a key the secret does not hold
	if err := cluster.openSVCPublishJobsKey(svc); err != nil {
		return err
	}
	var res []byte
	var err error
	if app := cluster.engineAppOfServer(s); app != nil {
		// an engine server: its definition is the one its template renders (the same
		// object, the server's service); refreshed here like any server's, so the rolling
		// restart and the restart carry a changed mount or container without reprovisioning
		res, err = cluster.OpenSVCGetAppTemplateV3(app)
		if err != nil {
			return err
		}
		// and the scripts its containers run from config keys: the start script and the
		// configurator render, written at provision, follow the build like the definition
		// (pg1 of pg-active-passive restarted on an old start script, 2026-10-06); the
		// jobs script has its own upgrade (checkPostgresJobsVersion)
		if script := appStartScript(app); script != "" {
			if err := svc.CreateConfigKeyValue(cluster.Name, app.Name, appStartScriptKey, script); err != nil { // create updates an existing key
				return fmt.Errorf("config key %s of %s: %w", appStartScriptKey, app.Name, err)
			}
		}
		// the configurator of the type its monitor declares (App.ConfiguratorType)
		if app.ConfiguratorType() != "" {
			script, err := cluster.AppConfiguratorScript(app)
			if err != nil {
				return err
			}
			if err := svc.CreateConfigKeyValue(cluster.Name, app.Name, appConfiguratorScriptKey, script); err != nil {
				return fmt.Errorf("config key %s of %s: %w", appConfiguratorScriptKey, app.Name, err)
			}
		}
	} else {
		if _, err = cluster.OpenSVCFoundDatabaseAgent(s); err != nil {
			return err
		}
		// the live placement is kept: a service provisioned pinned to one node stays
		// pinned, its data is on that node only (#2004)
		var liveNodes []string
		if cluster.dbFailoverPlacement() {
			if liveNodes, err = cluster.openSVCServiceNodes(svc, s.ServiceName); err != nil {
				return err
			}
		}
		res, err = s.generateDBTemplateV3(len(liveNodes) > 1, liveNodes)
		if err != nil {
			return err
		}
	}
	// pushed in place, returned once the node loaded it (#1792); its volume objects follow the
	// sizes it declares (a ColumnStore /dev/shm made at 512m)
	return cluster.openSVCBackendWith(svc).PushDefinition(cluster.describeServiceIdentity(s), res, s.URL, s.URL, true, nil)
}

func (cluster *Cluster) OpenSVCProvisionDatabaseService(s *ServerMonitor) error {
	if app := cluster.engineAppOfServer(s); app != nil {
		// An engine server (PostgreSQL member rendered from an app template): its service
		// is the app's, provisioned from that template; the database template would deploy
		// the cluster's default image under the member's name (MariaDB 13 answering on
		// pg1:5432, pg-logical 2026-10-08). The app provision's result is the server's.
		return cluster.OpenSVCProvisionAppService(app)
	}
	cluster.warnDBRunAsVolumeMismatch()
	svc := cluster.OpenSVCConnect()
	agent, err := cluster.OpenSVCFoundDatabaseAgent(s)
	if err != nil {
		return err
	}
	cluster.ResolveDatabaseImage(false) // the service definition carries a release, not a pointer (#1862)

	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		err = cluster.OpenSVCProvisionDatabaseV1(s, svc, agent)
	} else if svc.IsV3() {
		err = cluster.OpenSVCProvisionDatabaseV3(s, svc, agent)
	} else {
		err = cluster.OpenSVCProvisionDatabaseV2(s, svc, agent)
	}
	if err != nil {
		return err
	}
	cluster.WaitDatabaseStart(s)

	return nil
}

// OpenSVCUpdateDatabaseServiceConfig is the pull phase of an upgrade on the live definition (the
// backend's SetPullPolicy), once the service's agent is found.
func (cluster *Cluster) OpenSVCUpdateDatabaseServiceConfig(s *ServerMonitor, forcePull bool) error {
	b := cluster.openSVCBackend()
	if _, err := cluster.OpenSVCFoundDatabaseAgent(s); err != nil {
		return err
	}
	d := cluster.describeServiceIdentity(s)
	d.Delivery.Image = cluster.deployImage()
	return b.SetPullPolicy(d, forcePull)
}

func (cluster *Cluster) OpenSVCStopDatabaseService(server *ServerMonitor) error {
	return cluster.openSVCBackend().Stop(cluster.describeOpenSVCDatabase(server), openSVCDatabaseHandle(server), "")
}

// openSVCRemoveGaleraBootstrapCommandV3 removes the bootstrap option from the live service config
// of a Galera node that runs in its cluster (OpenSVC v3, #2636): the backend's
// RemoveGaleraBootstrapCommand. Nothing restarts.
func (cluster *Cluster) openSVCRemoveGaleraBootstrapCommandV3(svc opensvc.Collector, server *ServerMonitor) error {
	d := cluster.describeServiceIdentity(server)
	d.Database.Galera = cluster.GetTopologyTarget() == config.TopoMultiMasterWsrep
	return cluster.openSVCBackendWith(svc).RemoveGaleraBootstrapCommand(d)
}

func (cluster *Cluster) OpenSVCStartDatabaseService(server *ServerMonitor) error {
	return cluster.openSVCBackend().Start(cluster.describeOpenSVCDatabase(server), openSVCDatabaseHandle(server), "")
}

func (cluster *Cluster) OpenSVCRestartDatabaseService(server *ServerMonitor, node string, rid string) error {
	b := cluster.openSVCBackend()
	if err := validateRestartRid(rid); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Database restart validation failed: %s", err)
		return err
	}
	return b.Restart(cluster.describeServiceIdentity(server), openSVCDatabaseHandle(server), node, rid)
}

func (cluster *Cluster) OpenSVCAbortDatabaseService(server *ServerMonitor) error {
	return cluster.openSVCBackend().Abort(cluster.describeServiceIdentity(server))
}

func (cluster *Cluster) OpenSVCClearDatabaseInstanceState(server *ServerMonitor, node string) error {
	return cluster.openSVCBackend().ClearInstanceState(cluster.describeServiceIdentity(server), node)
}

func (cluster *Cluster) OpenSVCUnprovisionDatabaseService(server *ServerMonitor) error {
	if app := cluster.engineAppOfServer(server); app != nil {
		// An engine server: the app unprovision purges its service and the volume objects
		// of its template (pg1-drbd, not a database volume named pg1 that answers 404 and
		// leaves the member's DRBD volumes provisioned on every node, 2026-10-08).
		return cluster.OpenSVCUnprovisionAppService(app)
	}
	return cluster.openSVCBackend().Unprovision(cluster.describeOpenSVCUnprovision(server), openSVCDatabaseHandle(server))
}

func (cluster *Cluster) OpenSVCFoundDatabaseAgent(server *ServerMonitor) (opensvc.Host, error) {
	var clusteragents []opensvc.Host
	var agent opensvc.Host
	svc := cluster.OpenSVCConnect()
	agents, err := svc.GetNodes()
	if err != nil {
		cluster.SetState("ERR00082", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00082"], err), ErrFrom: "TOPO"})
	}
	if agents == nil {
		return agent, errors.New("Error getting OpenSVC node list")
	}
	names := cluster.GetDatabaseAgentNames(server)
	for _, node := range agents {
		// the server's agent list (engine app, prov-db-agents), every node when none
		if len(names) == 0 {
			clusteragents = append(clusteragents, node)
			continue
		}
		for _, n := range names {
			if n == node.Node_name {
				clusteragents = append(clusteragents, node)
				break
			}
		}
	}
	for i, srv := range cluster.Servers {

		if srv.Id == server.Id {
			if len(clusteragents) == 0 {
				return agent, errors.New("Indice not found in database node list")
			}
			return clusteragents[i%len(clusteragents)], nil
		}
	}
	return agent, errors.New("Indice not found in database node list")
}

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

// openSVCCurrentDatabaseImage reads env.docker_image from the service's current
// configuration on the orchestrator: the image the service runs today.
func (cluster *Cluster) openSVCCurrentDatabaseImage(server *ServerMonitor) string {
	return cluster.openSVCBackend().CurrentImage(cluster.describeServiceIdentity(server))
}

// openSVCFreezeDatabaseService holds the orchestrator off a database instance for the duration of
// a rolling stop/start (the backend's Freeze).
func (cluster *Cluster) openSVCFreezeDatabaseService(server *ServerMonitor) error {
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		return nil
	}
	return cluster.openSVCBackend().Freeze(cluster.describeServiceIdentity(server), openSVCDatabaseHandle(server))
}

// openSVCUnfreezeDatabaseService gives the instance back to the orchestration after the start.
func (cluster *Cluster) openSVCUnfreezeDatabaseService(server *ServerMonitor) error {
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		return nil
	}
	return cluster.openSVCBackend().Unfreeze(cluster.describeServiceIdentity(server), openSVCDatabaseHandle(server))
}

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

// openSVCResizer resizes the container cgroup live through the OpenSVC PG update
// API (om3 v3). The client can-change script (if any) still gates feasibility.
type openSVCResizer struct{ cluster *Cluster }

func (r openSVCResizer) CanConfigResize(server *ServerMonitor, grow bool) (ResizeFeasibility, error) {
	return r.cluster.RunDynamicResourceCanChangeScript(server, grow)
}

func (r openSVCResizer) ConfigResize(server *ServerMonitor, grow bool) (bool, error) {
	return r.cluster.openSVCResize(server, grow)
}

func (r openSVCResizer) ConfigResizeApp(app *App, grow bool) (bool, error) {
	return r.cluster.openSVCResizeApp(app)
}

func (r openSVCResizer) ResizeDisk(server *ServerMonitor, gb int) (bool, error) {
	return r.cluster.openSVCResizeDisk(server, gb)
}

func (r openSVCResizer) ResizeAppDisk(app *App, gb int) (bool, error) {
	return r.cluster.openSVCResizeAppDisk(app, gb)
}

// openSVCApplyPGKeywords writes process-group (cgroup) keywords into the service
// DEFAULT section, waits for the node to LOAD the new config, then re-applies the
// limits live via the om3 pg update action -- no restart. Shared by the memory and
// cpu live resizes. v3 only (the caller checks IsV3).
func (cluster *Cluster) openSVCApplyPGKeywords(server *ServerMonitor, kv map[string]string) error {
	return cluster.openSVCApplyServicePGKeywords(server.ServiceName, []string{server.Agent}, kv)
}

// openSVCApplyServicePGKeywords writes the pg keywords of a service and runs its pg update on
// each node (the backend's ApplyPGKeywords).
func (cluster *Cluster) openSVCApplyServicePGKeywords(serviceName string, nodes []string, kv map[string]string) error {
	return cluster.openSVCBackend().ApplyPGKeywords(serviceName, nodes, kv)
}

func (cluster *Cluster) openSVCSettleAndPGUpdate(svc opensvc.Collector, ns, kind, svcname, node string) error {
	return cluster.openSVCBackendWith(svc).SettleAndPGUpdate(ns, kind, svcname, node)
}

// openSVCWriteServiceKeywords rewrites keywords of one section of the server's service
// config and PUTs it back (the om3 config is the source of truth; the daemon reloads it).
// Returns the namespace, kind and name of the service for the caller's next action.
func (cluster *Cluster) openSVCWriteServiceKeywords(server *ServerMonitor, section string, kv map[string]string) (ns, kind, svcname string, err error) {
	return cluster.openSVCWriteObjectKeywords(server.ServiceName, section, kv)
}

func (cluster *Cluster) openSVCWriteObjectKeywords(serviceName string, section string, kv map[string]string) (ns, kind, svcname string, err error) {
	return cluster.openSVCBackend().WriteObjectKeywords(serviceName, section, kv)
}

// openSVCResizeDisk moves the server's data volume live (#1854): env.size on the service
// (what volume#01 declares, so a later provision agrees) then the om3 resize action on the
// volume object <ns>/vol/<svcname>, which writes the size into the volume config and moves
// the chain down to the head dataset. Up or down: rc40 grows only, so a shrink comes back
// with the volume untouched and is tracked (WARN0221) until the om3 release that lowers a
// quota down to the used data. The cap that the tree really gets follows the zfs quota
// keyword and moves with that same release; until then the action moves the head's
// refquota. v3 only: v2 has no resize action, reprovision instead.
func (cluster *Cluster) openSVCResizeDisk(server *ServerMonitor, gb int) (bool, error) {
	svc := cluster.OpenSVCConnect()
	if !svc.IsV3() {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
			"OpenSVC v2 has no volume resize, scheduling reprovision on %s", server.URL)
		server.SetReprovCookieFor(ReprovReasonDiskSize)
		return false, nil
	}
	size := strconv.Itoa(gb) + "g"
	ns, _, svcname, err := cluster.openSVCWriteServiceKeywords(server, "env", map[string]string{"size": size})
	if err != nil {
		return false, err
	}
	applied, above, err := cluster.openSVCResizeVolume(svc, ns, svcname, gb, server.URL)
	if err != nil {
		return false, err
	}
	if above != 0 {
		// rc40 grows only: the declaration moved (env.size), the volume did not -- tracked as
		// WARN0221 until the om3 release that lowers a quota down to the used data
		server.DiskResizeRefused = nil
		server.DiskQuotaAbove = &DiskQuotaAbove{DeclaredGB: gb, VolumeBytes: above, Since: time.Now()}
		return false, nil
	}
	if applied {
		server.DiskQuotaAbove = nil
	}
	return applied, nil
}

func (cluster *Cluster) openSVCResizeVolume(svc opensvc.Collector, ns, volname string, gb int, who string) (applied bool, above int64, err error) {
	return cluster.openSVCBackendWith(svc).ResizeVolume(ns, volname, gb, who)
}

// openSVCResize moves the container MEMORY cap on the om3 PG slice live (pg_mem_limit
// + pg update) — no restart. Only available on OpenSVC v3 (pg update is a v3 action);
// on v2 it falls back to a restart. Grow safety is enforced by the caller ordering
// (infra before the DB memory raise).
func (cluster *Cluster) openSVCResize(server *ServerMonitor, grow bool) (bool, error) {
	if cluster.Conf.ProvDBDockerRunArgsLimit {
		// the container is capped at the docker scope (--memory in its run args, WARN0214): a
		// pg_mem_limit on the om3 slice would not raise that cap, and reporting the resize applied
		// would grow the database's buffers (innodb_buffer_pool_size) inside the unchanged cap: an
		// OOM. Not applied: the new size takes effect at a restart (the run args rendered again),
		// as the cpu path does (ResizeDynamicResources: OpenSVC && !ProvDBDockerRunArgsLimit).
		cluster.CheckDynamicResourceDeploymentReady()
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn,
			"Live memory resize not applied on %s: the container's memory is capped by its docker run args (prov-db-docker-run-args-limit), which a live cgroup change does not move; the database memory is kept as it is and a restart is scheduled to apply the new size", server.URL)
		server.SetRestartCookie()
		return false, nil
	}
	svc := cluster.OpenSVCConnect()
	if !svc.IsV3() {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
			"OpenSVC v2 has no live pg update, scheduling restart on %s", server.URL)
		server.SetRestartCookie()
		return false, nil
	}
	memMB, err := config.ParseUnitMeasurementToInt("M,bytes,required", cluster.Conf.ProvMem, true)
	if err != nil {
		return false, err
	}
	kv := map[string]string{"pg_mem_limit": strconv.FormatInt(int64(memMB)*1024*1024, 10)}
	if err := cluster.openSVCApplyPGKeywords(server, kv); err != nil {
		return false, err
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
		"OpenSVC live cgroup resize applied on %s (pg_mem_limit=%dMB)", server.URL, memMB)
	return true, nil
}

// openSVCResizeCPU moves the container CPU cap on the om3 PG slice live (pg_cpu_quota
// + pg update), the cpu twin of openSVCResize. Only meaningful when the cap lives on
// the slice (prov-db-docker-run-args-limit off, see WARN0214): under a docker --cpus
// cap the tighter docker scope binds and the slice change has no effect.
func (cluster *Cluster) openSVCResizeCPU(server *ServerMonitor) error {
	if _, err := strconv.ParseFloat(cluster.Conf.ProvCores, 64); err != nil {
		return fmt.Errorf("invalid prov-db-cpu-cores %q", cluster.Conf.ProvCores)
	}
	// the slice cap is the plan's contract (tier x cores per DBU), never below the
	// technical cores the resize just moved (GetDBContainerCPUCapCores)
	// in logical CPUs on the server's node: an SMT node gets threads-per-core/gain per core (smt.go)
	cores := cluster.cpuQuotaCoresOnNode(serverNode(server), cluster.GetDBContainerCPUCapCores())
	q := OpenSVCCPUQuotaKeyword(cores)
	if err := cluster.openSVCApplyPGKeywords(server, map[string]string{"pg_cpu_quota": q}); err != nil {
		return err
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
		"OpenSVC live cgroup resize applied on %s (pg_cpu_quota=%s = %.2f cores)", server.URL, q, cores)
	return nil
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

// ApplyOpenSVCPGCapIfPending runs the pg update armed by ArmOpenSVCPGCap on a connected
// server, then drops the cookie; a failure keeps it for the next tick. It also reconciles
// the keywords themselves: when the object's pg_cpu_quota/pg_mem_limit differ from what
// prov-db-* say (a renderer change, a plan change applied elsewhere, a hand edit), they are
// rewritten and applied -- no definition stays stale until the next restart (mahebourg kept
// "200%@all" = 64 cores after the quota unit fix, 2026-10-07). Checked once a minute.
func (server *ServerMonitor) ApplyOpenSVCPGCapIfPending() {
	cluster := server.ClusterGroup
	if cluster.GetOrchestrator() != config.ConstOrchestratorOpenSVC || cluster.Conf.ProvOpensvcUseCollectorAPI || server.IsDown() {
		return
	}
	if !server.hasCookie(cookiePGCapPending) {
		if cluster.StateMachine.GetHeartbeats()%30 == 0 && atomic.CompareAndSwapInt32(&server.pgCapInFlight, 0, 1) {
			go func() {
				defer atomic.StoreInt32(&server.pgCapInFlight, 0)
				server.reconcileOpenSVCPGCap()
			}()
		}
		return
	}
	// Off the monitor tick: the om3 calls are bounded by the client's context timeout but a
	// slow daemon must not stall this server's refresh (PR #1899 review); one run at a time.
	if !atomic.CompareAndSwapInt32(&server.pgCapInFlight, 0, 1) {
		return
	}
	go func() {
		defer atomic.StoreInt32(&server.pgCapInFlight, 0)
		server.applyOpenSVCPGCap()
	}()
}

// applyOpenSVCPGCap is the pg update of a pending cap, run off the tick.
func (server *ServerMonitor) applyOpenSVCPGCap() {
	cluster := server.ClusterGroup
	svc := cluster.OpenSVCConnect()
	if !svc.IsV3() {
		server.delCookie(cookiePGCapPending)
		return
	}
	node := server.placementNode()
	if err := svc.PGUpdateInstanceV3(node, server.ServiceName, ""); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "OpenSVC pg update after start failed on %s (node %s), retried next tick: %s", server.URL, node, err)
		return
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "OpenSVC pg update after start on %s (node %s): container cap applied on the PG slice", server.URL, node)
	server.delCookie(cookiePGCapPending)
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

// reconcileOpenSVCPGCap compares the object's pg keywords with the desired cap and, when
// they differ, writes and applies them live (openSVCApplyPGKeywords). Servers whose cap is
// a docker limit (plain database servers with prov-db-docker-run-args-limit) are left alone.
func (server *ServerMonitor) reconcileOpenSVCPGCap() {
	cluster := server.ClusterGroup
	if cluster.Conf.ProvDBDockerRunArgsLimit && cluster.engineAppOfServer(server) == nil {
		return
	}
	b := cluster.openSVCBackend()
	if !b.Svc.IsV3() {
		return
	}
	desired := cluster.openSVCDesiredPGCap(server)
	keys := make([]string, 0, len(desired))
	for k := range desired {
		keys = append(keys, k)
	}
	current := b.DefinitionKeywords(server.ServiceName, "DEFAULT", keys)
	if current == nil {
		return
	}
	stale := map[string]string{}
	for k, v := range desired {
		if cur := current[k]; cur != v {
			stale[k] = cur
		}
	}
	if len(stale) == 0 {
		return
	}
	if err := cluster.openSVCApplyPGKeywords(server, desired); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "OpenSVC PG cap of %s could not be reconciled: %s", server.URL, err)
		return
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "OpenSVC PG cap of %s reconciled to %v (was %v)", server.URL, desired, stale)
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
	cur, err := svc.GetSecretKeyValueV3(cluster.Name, "env", "MYSQL_ROOT_PASSWORD")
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

func (cluster *Cluster) OpenSVCProvisionReloadHaproxyConf(Conf string) string {
	svc := cluster.OpenSVCConnect()
	svc.SetRulesetVariableValue("mariadb.svc.mrm.proxy.cnf.haproxy", "proxy_cnf_haproxy", Conf)
	return ""
}

// openSVCGrowDefinitionVolumes grows the volume objects of a pushed definition (the backend's
// GrowDefinitionVolumes) through the push's connection.
func (cluster *Cluster) openSVCGrowDefinitionVolumes(svc opensvc.Collector, serviceName, node string, definition []byte, owner, ownerID string, server bool) {
	cluster.openSVCBackendWith(svc).GrowDefinitionVolumes(serviceName, node, definition, owner, ownerID, server)
}
