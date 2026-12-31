// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/kvstore"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	k8sbackend "github.com/signal18/replication-manager/plugins/orchestrators/kubernetes"
	"github.com/signal18/replication-manager/utils/state"
	"k8s.io/client-go/kubernetes"
)

// The seam of the Kubernetes backend (plugins/orchestrators/kubernetes, SERVICE_DESCRIPTION.md
// sections 3 and 8): the backend implements the Service and the Namespace itself; the cluster
// gives it, at its construction, its settings (built from the configuration at each call), its
// loggers, the services the descriptions describe (the handles, asked lazily) and the cluster's
// credential values and sinks. What is left here takes cluster types or is the cluster's own:
// the layouts, the init credentials, the database resizer (the composition), the DBU sensor's
// tick and states, the pending Pod resize kept on the server, and the K8S* names the API, the
// server package and the regression tests call.

// k8sOrchestrator is the Kubernetes backend of the Orchestrator interface: the backend's
// Orchestrator (Service, Namespace, the inventory, the rotation and the follow of the Secret's
// keys) and the cluster-side part.
type k8sOrchestrator struct {
	*k8sbackend.Orchestrator
	k8sClusterSide
}

// k8sClusterSide is what the cluster's types force to stay here. The not-supported answers of the
// leftovers sit one level below (k8sLeftovers), so the backend's own answers, its embedded
// not-supported ones included, are the ones the composition promotes.
type k8sClusterSide struct {
	k8sLeftovers
	cluster *Cluster
}

type k8sLeftovers struct {
	unsupportedOrchestrator
}

var _ Orchestrator = (*k8sOrchestrator)(nil)

func newK8sOrchestrator(cluster *Cluster, name string) *k8sOrchestrator {
	return newK8sOrchestratorWith(cluster, name, nil)
}

// newK8sOrchestratorWith is the backend on a given client (a test's fake clientset), nil for the
// one built from kube-config at each call.
func newK8sOrchestratorWith(cluster *Cluster, name string, client kubernetes.Interface) *k8sOrchestrator {
	o := &k8sOrchestrator{}
	o.cluster = cluster
	o.unsupportedOrchestrator.orch = o
	o.Orchestrator = k8sbackend.NewOrchestrator(name, k8sbackend.Seam{
		Settings: cluster.k8sSettingsOf,
		Log:      cluster.k8sLog,
		LogGeneral: func(level string, format string, args ...interface{}) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, level, format, args...)
		},
		Database: func(d ServiceDescription) k8sbackend.DatabaseServer {
			return k8sDatabaseHandle{cluster: cluster, server: cluster.serviceOf(d).server}
		},
		Proxy: func(d ServiceDescription) k8sbackend.ProxyServer {
			return k8sProxyHandle{cluster: cluster, prx: cluster.serviceOf(d).proxy}
		},
		App: func(d ServiceDescription) k8sbackend.AppHandle {
			return k8sAppHandle{cluster: cluster, app: cluster.serviceOf(d).app}
		},
		Unsupported:           &o.unsupportedOrchestrator,
		Credentials:           k8sCredentials{cluster},
		ErrServerStore:        errServerStoreOrchestrator,
		SetNodeHostnameLabels: cluster.setK8sNodeHostnameLabels,
		Client:                client,
	})
	return o
}

func (o *k8sClusterSide) Layout(server *ServerMonitor) ServiceLayout {
	return o.cluster.databaseLayout(server)
}

func (o *k8sClusterSide) ProxyLayout(prx DatabaseProxy) ServiceLayout {
	return o.cluster.proxyLayout(prx)
}

// InitCredentials: the init containers' API auth header (k8sAPIAuthHeaderValue) and the jobs key.
func (o *k8sClusterSide) InitCredentials() []initCredential {
	return []initCredential{
		{key: k8sSecretKeyAPIAuthHeader, value: k8sAPIAuthHeaderValue(o.cluster), onlyIfPresent: true},
		o.cluster.jobsKeyCredential(),
	}
}

// DatabaseResizer is the in-place Pod resize, memory and cpu in one patch, selected only when the
// Pod carries the Requests == Limits pair (prov-db-docker-run-args-limit,
// k8sbackend.DatabaseContainerResources): an uncapped Pod has nothing to resize and keeps the
// script/restart path.
func (o *k8sClusterSide) DatabaseResizer() (ResourceResizer, error) {
	if o.cluster.Conf.ProvDBDockerRunArgsLimit {
		return k8sResizer{o.cluster}, nil
	}
	return scriptResizer{o.cluster}, nil
}

// k8sService is the backend for a call outside the registry (the K8S* names, the sensor, the
// resize): it keeps no state, so a fresh one is the registered one.
func (cluster *Cluster) k8sService() *k8sbackend.Orchestrator {
	return newK8sOrchestrator(cluster, config.ConstOrchestratorKubernetes).Orchestrator
}

// The settings, built at each call.

// k8sClusterDomain resolves the Kubernetes cluster's DNS domain from prov-orchestrator-cluster,
// falling back to "cluster.local" when unset or left at "local" (that flag's own CLI default is
// OpenSVC-oriented, not a real --cluster-domain, and would otherwise build an unresolvable
// ".svc.local").
func k8sClusterDomain(cluster *Cluster) string {
	if cluster.Conf.ProvOrchestratorCluster != "" && cluster.Conf.ProvOrchestratorCluster != "local" {
		return cluster.Conf.ProvOrchestratorCluster
	}
	return "cluster.local"
}

// k8sSettingsOf are the settings of scope, copied now: the base ones, with the per-pod domain the
// database servers are known by (GetDomain), or with the proxies' computed values (the ProxySQL
// image from the databases' versions, the MaxScale config flavour); the domain's alone.
func (cluster *Cluster) k8sSettingsOf(scope k8sbackend.Scope) k8sbackend.Settings {
	switch scope {
	case k8sbackend.ScopeDomain:
		return k8sbackend.Settings{Namespace: cluster.Name, NetCNI: cluster.Conf.ProvNetCNI, ClusterDomain: k8sClusterDomain(cluster)}
	case k8sbackend.ScopeDatabase:
		s := cluster.k8sSettings()
		s.Domain = cluster.GetDomain()
		return s
	case k8sbackend.ScopeProxy:
		s := cluster.k8sSettings()
		s.ProxysqlImage = cluster.ProxysqlImage()
		s.MaxscalePinloki = cluster.MaxscaleUsesPinloki()
		return s
	}
	return cluster.k8sSettings()
}

// k8sSettings are the base settings the backend reads, copied now.
func (cluster *Cluster) k8sSettings() k8sbackend.Settings {
	conf := cluster.Conf
	s := k8sbackend.Settings{
		Namespace:             cluster.Name,
		KubeConfig:            conf.KubeConfig,
		ClusterDomain:         k8sClusterDomain(cluster),
		ImageForcePull:        conf.ProvKubeImageForcePull,
		PVCLayout:             conf.ProvKubePVCLayout,
		StorageClass:          conf.ProvKubeStorageClass,
		ProxyStorageClass:     conf.ProvKubeProxyStorageClass,
		DiskSize:              conf.ProvDisk,
		ProxyDiskSize:         conf.ProvProxDisk,
		NetCNI:                conf.ProvNetCNI,
		MonitorAddress:        conf.MonitorAddress,
		APIPort:               conf.APIPort,
		HTTPPort:              conf.HttpPort,
		APIServer:             conf.ApiServ,
		DRURLs:                cluster.bootstrapDRURLs(),
		APISecureConfig:       conf.APISecureConfig,
		AuthHeader:            conf.APISecureConfig,
		ContainerLimits:       conf.ProvDBDockerRunArgsLimit,
		SystemResources:       conf.MonitoringSystemResources,
		Memory:                conf.ProvMem,
		HaproxyMode:           conf.HaproxyMode,
		HaproxyStatPort:       conf.HaproxyStatPort,
		MaxscaleRestAPI:       conf.MxsRestApi,
		MaxscaleRestPort:      conf.MxsRestPort,
		MaxscaleBinlogPort:    conf.MxsBinlogPort,
		MaxscaleMaxinfoPort:   conf.MxsMaxinfoPort,
		MaxscaleGetInfoMethod: conf.MxsGetInfoMethod,
		MaxscaleMode:          conf.MxsMode,
		HaproxyImage:          conf.ProvProxHaproxyImg,
		MaxscaleImage:         conf.ProvProxMaxscaleImg,
	}
	if u, ok := cluster.GetAPIUsers()["admin"]; ok && u.Grants != nil && u.Grants[config.GrantDBConfigFlag] {
		s.AdminConfigGrant = true
	}
	return s
}

// k8sLog is the orchestrator module's logger the backend writes with.
func (cluster *Cluster) k8sLog(level string, format string, args ...interface{}) {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, level, format, args...)
}

// k8sBackend is the backend of one call, with the base settings.
func (cluster *Cluster) k8sBackend() *k8sbackend.Backend {
	return cluster.k8sService().Backend(k8sbackend.ScopeBase)
}

// The nodes' hostname labels, kept on the cluster across a rebuild of its orchestrators.

func (cluster *Cluster) setK8sNodeHostnameLabels(labels map[string]string) {
	cluster.k8sNodeHostnameLabelsMu.Lock()
	cluster.k8sNodeHostnameLabels = labels
	cluster.k8sNodeHostnameLabelsMu.Unlock()
}

// k8sHostnameLabel returns the cached "kubernetes.io/hostname" label value for a node (populated
// by the last nodes list), falling back to nodeName if it was never captured (e.g. no nodes/list
// has run yet) or the node reported no such label. This avoids a per-node nodes/get call -- a
// least-privilege RBAC setup that grants nodes/list but not nodes/get still gets correct
// NodeSelector placement.
func (cluster *Cluster) k8sHostnameLabel(nodeName string) string {
	cluster.k8sNodeHostnameLabelsMu.RLock()
	label, ok := cluster.k8sNodeHostnameLabels[nodeName]
	cluster.k8sNodeHostnameLabelsMu.RUnlock()
	if ok && label != "" {
		return label
	}
	return nodeName
}

// The handles: the server and the proxy as the backend asks them while an action runs.

// k8sDatabaseHandle is a database server for the backend (k8sbackend.DatabaseServer).
type k8sDatabaseHandle struct {
	cluster *Cluster
	server  *ServerMonitor
}

func (h k8sDatabaseHandle) Name() string     { return h.server.Name }
func (h k8sDatabaseHandle) URL() string      { return h.server.URL }
func (h k8sDatabaseHandle) Password() string { return h.server.Pass }

// ResolveImage records the release prov-db-image means today; a failure renders the declared name.
func (h k8sDatabaseHandle) ResolveImage()       { h.cluster.ResolveDatabaseImage(false) }
func (h k8sDatabaseHandle) DeployImage() string { return h.cluster.deployImage() }
func (h k8sDatabaseHandle) Resources() orchestrators.Resources {
	return h.cluster.describeContainerResources()
}

func (h k8sDatabaseHandle) LiveResize(grow bool) error {
	_, err := h.cluster.resourceResizer().ConfigResize(h.server, grow)
	return err
}

func (h k8sDatabaseHandle) VolumeLayout(serviceDirs bool) {
	h.cluster.warnDBRunAsVolumeMismatchFor(serviceDirs)
}

// podNodeOf is the node a pod placed on an agent selects, a database's or an engine member's.
func (cluster *Cluster) podNodeOf(agent Agent) string {
	return cluster.k8sHostnameLabel(agent.HostName)
}

func (h k8sDatabaseHandle) NodeHostnameLabel() (string, error) {
	agent, err := h.cluster.GetDatabaseAgent(h.server)
	if err != nil {
		h.cluster.LogModulePrintf(h.cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not provision database  %s ", err)
		return "", err
	}
	return h.cluster.podNodeOf(agent), nil
}

func (h k8sDatabaseHandle) Describe() ServiceDescription {
	return h.cluster.describeDatabaseForKubernetes(h.server)
}

func (h k8sDatabaseHandle) SensorForbidden(err error) error {
	cluster := h.cluster
	cluster.SetState("WARN0212", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0212"], cluster.Name), ErrFrom: "CONF"})
	capErr := fmt.Errorf(clusterError["ERR00113"], h.server.Name, err)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "%s", capErr)
	return capErr
}

func (h k8sDatabaseHandle) WaitStarted() { h.cluster.WaitDatabaseStart(h.server) }

func (h k8sDatabaseHandle) EngineApp() (k8sbackend.AppHandle, bool) {
	if app := h.cluster.engineAppOfServer(h.server); app != nil {
		return k8sAppHandle{h.cluster, app}, true
	}
	return nil, false
}

// k8sProxyHandle is a proxy for the backend (k8sbackend.ProxyServer): its render, and the states
// of a refused name.
type k8sProxyHandle struct {
	cluster *Cluster
	prx     DatabaseProxy
}

func (h k8sProxyHandle) Describe() ServiceDescription {
	return h.cluster.describeProxyForKubernetes(h.prx)
}

func (h k8sProxyHandle) Refused(err error) error {
	cluster, prx := h.cluster, h.prx
	var code string
	switch e := err.(type) {
	case *k8sbackend.ProxyNameError:
		code = "ERR00110"
		err = fmt.Errorf(clusterError[code], prx.GetName(), strings.Join(e.Errs, "; "))
	case *k8sbackend.ProxyCollisionError:
		code = "ERR00109"
		c := e.Collision
		err = fmt.Errorf(clusterError[code], prx.GetType(), prx.GetName(), c.ObjectKind, c.ObjectName, c.OwnerType, c.RecoveryHint(cluster.Name))
	default:
		return err
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "%s", err)
	if cluster.StateMachine != nil {
		cluster.StateMachine.AddState(code, state.State{ErrType: "ERROR", ErrDesc: err.Error(), ErrFrom: "PROXY", ServerUrl: prx.GetName()})
	}
	return err
}

// k8sAppHandle is an app for the backend (k8sbackend.AppHandle): the steps of the common code the
// OpenSVC handle (openSVCApp) takes.
type k8sAppHandle struct {
	cluster *Cluster
	app     *App
}

var _ k8sbackend.AppHandle = k8sAppHandle{}

func (h k8sAppHandle) Name() string             { return h.app.Name }
func (h k8sAppHandle) RefuseMonitorOnly() error { return h.cluster.refuseMonitorOnlyApp(h.app) }
func (h k8sAppHandle) ProvisionDatabase() error { return h.cluster.ProvisionAppDatabase(h.app) }
func (h k8sAppHandle) RenewToken() error {
	_, err := h.cluster.RenewAppAPIToken(h.app)
	return err
}
func (h k8sAppHandle) ValidateVolumeSizes() error { return validateAppVolumeSizes(h.app) }
func (h k8sAppHandle) AdoptEngineCredential()     { h.cluster.adoptEngineAppCredential(h.app) }
func (h k8sAppHandle) Volumes() []string          { return h.app.GetVolumes(true) }
func (h k8sAppHandle) ReportSecret(key, value string) {
	h.cluster.reportOrchestratorSecret(h.app.Name, key, value)
}

func (h k8sAppHandle) MapsDigest() string { return h.cluster.appMapsDigest(h.app) }

// Values resolves the app's variable maps (app_maps.go).
func (h k8sAppHandle) Values() (k8sbackend.AppValues, error) {
	values := k8sbackend.AppValues{Config: map[string]string{}, Secret: map[string]string{}}
	add := func(keys []appMapKey) {
		for _, k := range keys {
			if k.secret {
				values.Secret[k.name] = k.value
			} else {
				values.Config[k.name] = k.value
			}
		}
	}
	maps := h.cluster.appVariableMaps(h.app)
	add(maps.variables)
	for _, group := range maps.then {
		keys, err := group()
		if err != nil {
			return k8sbackend.AppValues{}, err
		}
		add(keys)
	}
	return values, nil
}

// EngineScripts are the scripts the OpenSVC backend refreshes with the definition, and the jobs script.
func (h k8sAppHandle) EngineScripts() (map[string]string, error) {
	scripts := map[string]string{}
	for _, e := range (openSVCApp{h.cluster, h.app}).EngineScripts() {
		script, err := e.Script()
		if err != nil {
			return nil, err
		}
		scripts[e.Key] = script
	}
	if script := appJobsScript(h.app); script != "" {
		scripts[appJobsScriptKey] = script
	}
	return scripts, nil
}

// Describe describes the app after the checks of its OpenSVC rendering (openSVCAppTemplateSectionMap).
// A replicated engine member (app_engine_member.go) has its data on the databases' storage class and,
// when it was given its one agent, runs on that node, as a database server.
func (h k8sAppHandle) Describe() (ServiceDescription, error) {
	if h.app.AppConfig.ProvAppDockerImg == "" {
		return ServiceDescription{}, errors.New("App image is not defined in app config")
	}
	if err := h.cluster.validateAppDeploymentForService(h.app); err != nil {
		return ServiceDescription{}, err
	}
	d := h.cluster.describeApp(h.app)
	if h.cluster.isReplicatedEngineMember(h.app.AppConfig) {
		d.Volume.Pool = h.cluster.Conf.ProvKubeStorageClass
		if agents := splitAgents(d.App.Agents); len(agents) == 1 {
			agent, err := h.cluster.GetAgentInOrchetrator(agents[0])
			if err != nil {
				return ServiceDescription{}, fmt.Errorf("agent %s: %w", agents[0], err)
			}
			d.Placement.Node = h.cluster.podNodeOf(agent)
		}
	}
	return d, nil
}

// DefinitionResult keeps a refused definition on the app (APPERR012) until one is accepted.
func (h k8sAppHandle) DefinitionResult(err error) {
	if err != nil {
		h.app.setServiceDefinitionError(err.Error())
		return
	}
	h.app.setServiceDefinitionError("")
}

// k8sCredentials are the cluster's credential values and sinks the Secret writes use.
type k8sCredentials struct{ cluster *Cluster }

func (c k8sCredentials) StoreItem(key, value string) kvstore.StoreItem {
	return kvstore.StoreItem{Entry: orchestratorStoreEntry, Key: key, Version: c.cluster.selfVersion(value)}
}
func (c k8sCredentials) StoreTimeout() kvstore.Timeout { return c.cluster.storeTimeout() }
func (c k8sCredentials) Report(key, value string) {
	c.cluster.reportOrchestratorSecret("env", key, value)
}
func (c k8sCredentials) Queue(key, value string) { c.cluster.queueOrchestrator(key, value) }
func (c k8sCredentials) AuthHeader() string      { return k8sAPIAuthHeaderValue(c.cluster) }
func (c k8sCredentials) JobsKey() string         { return c.cluster.GetJobsKey() }

// k8sAPIAuthHeaderValue computes the base64 "admin:<password>" Basic Auth value the init
// container's bootstrap wget calls send. Uses "admin", falling back to the default password
// "repman" -- same convention as every other bootstrap credential injection in this codebase.
// Returns "" when api-credentials-secure-config is off, since the endpoint doesn't enforce auth in
// that case and embedding a real credential regardless would be needless exposure.
func k8sAPIAuthHeaderValue(cluster *Cluster) string {
	if !cluster.Conf.APISecureConfig {
		return ""
	}
	adminPass := "repman"
	if u, ok := cluster.GetAPIUsers()["admin"]; ok {
		adminPass = u.Password
	}
	return base64.StdEncoding.EncodeToString([]byte("admin:" + adminPass))
}

// The names of the backend the common code uses.

const k8sSecretKeyAPIAuthHeader = k8sbackend.SecretKeyAPIAuthHeader

// k8sConfiguredPVCLayout validates prov-kube-pvc-layout (cluster_set.go).
var k8sConfiguredPVCLayout = k8sbackend.ConfiguredPVCLayout

// The K8S* names the API, the server package and the regression tests call.

// K8SConnectAPI builds the Kubernetes clientset from kube-config (the regression tests use it).
func (cluster *Cluster) K8SConnectAPI() (*kubernetes.Clientset, error) {
	return cluster.k8sBackend().ConnectAPI()
}

// K8SGetStorageClasses lists the StorageClass names (the provisioning GUI's dropdown).
func (cluster *Cluster) K8SGetStorageClasses() ([]string, error) {
	return cluster.k8sService().StorageClasses()
}

// K8SDatabaseManifests are the live objects of a database service (the API's viewer).
type K8SDatabaseManifests = k8sbackend.DatabaseManifests

func (cluster *Cluster) K8SGetDatabaseManifests(s *ServerMonitor) K8SDatabaseManifests {
	return cluster.k8sBackend().GetDatabaseManifests(s.Name)
}

// K8SForceRepullDatabaseService is the Service's Restart of the server: the rolling pod
// replacement.
func (cluster *Cluster) K8SForceRepullDatabaseService(s *ServerMonitor) error {
	return cluster.k8sService().Restart(cluster.describeServiceIdentity(s), "", "")
}

// K8SRestartDatabaseService restarts the server's pod in place of the rollout (the regression
// tests use it).
func (cluster *Cluster) K8SRestartDatabaseService(s *ServerMonitor) error {
	client, err := cluster.k8sBackend().Connect()
	if err != nil {
		return err
	}
	return cluster.k8sBackend().RestartDatabase(client, s.Name, cluster.describeContainerResources())
}

// The DBU resource sensor: the cadence and the states are the cluster's, the reads the backend's.

const (
	k8sResourceSensorCheckEveryNHeartbeats = k8sbackend.ResourceSensorCheckEveryNHeartbeats
	// k8sResourceSensorFreshnessWindow is how stale the last successful DBU reading may be before
	// the sensor is considered not actually delivering data: one notion of "stale" for every
	// orchestrator.
	k8sResourceSensorFreshnessWindow = resourceSensorFreshnessWindow
)

type k8sSensorStates struct{ cluster *Cluster }

func (st k8sSensorStates) PolicyMissing() {
	st.cluster.SetState("WARN0212", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0212"], st.cluster.Name), ErrFrom: "CONF"})
}

func (st k8sSensorStates) RuntimeBroken(url, reason string) {
	st.cluster.SetState("WARN0215", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0215"], url, reason), ErrFrom: "CONF"})
}

func (st k8sSensorStates) Preserve(code string) { st.cluster.GetStateMachine().PreserveState(code) }

// k8sSensorServer is a server as the sensor check reads it: its last DBU reading by repman's own
// clock (resourceReadingAge prefers ReceivedAt, the same clock the WARN0218 gate uses).
func k8sSensorServer(s *ServerMonitor) k8sbackend.SensorServer {
	return k8sbackend.SensorServer{Name: s.Name, URL: s.URL, Reading: func() (bool, time.Duration) {
		if s.DBUConsumed == nil {
			return false, 0
		}
		age, _ := s.resourceReadingAge()
		return true, age
	}}
}

// CheckK8SResourceSensor observes whether the DBU resource sensor can actually run (WARN0212,
// WARN0215: k8sbackend.CheckResourceSensor), every k8sResourceSensorCheckEveryNHeartbeats
// heartbeats; the states are preserved in between and while the API is unreachable.
func (cluster *Cluster) CheckK8SResourceSensor() {
	if !cluster.Conf.MonitoringSystemResources || cluster.GetOrchestrator() != config.ConstOrchestratorKubernetes {
		return
	}
	// Slow cadence: only hit the API every N heartbeats, preserve in between.
	if cluster.StateMachine.GetHeartbeats()%k8sResourceSensorCheckEveryNHeartbeats != 0 {
		cluster.GetStateMachine().PreserveState("WARN0212")
		cluster.GetStateMachine().PreserveState("WARN0215")
		return
	}
	client, err := cluster.K8SConnectAPI()
	if err != nil {
		cluster.GetStateMachine().PreserveState("WARN0212") // API unreachable: keep the last verdict
		cluster.GetStateMachine().PreserveState("WARN0215")
		return
	}
	cluster.checkK8SResourceSensorWithClient(client)
}

func (cluster *Cluster) checkK8SResourceSensorWithClient(client kubernetes.Interface) {
	var servers []k8sbackend.SensorServer
	for _, s := range cluster.Servers {
		if s == nil || !s.HasProvisionCookie() {
			continue
		}
		servers = append(servers, k8sSensorServer(s))
	}
	cluster.k8sBackend().CheckResourceSensor(client, servers, k8sResourceSensorFreshnessWindow, k8sSensorStates{cluster})
}

// The live Pod resize: the pending state lives on the server (and on the cluster, keyed by the
// server's id, across a monitor recreation); the backend patches and confirms.

// K8sMemoryResizeState is a native Pod memory resize awaiting kubelet confirmation.
type K8sMemoryResizeState = k8sbackend.ResizeState

const k8sResizeConfirmTimeout = k8sbackend.ResizeConfirmTimeout

// GetPendingK8sMemoryResize/SetPendingK8sMemoryResize are the only sanctioned access to
// server.pendingK8sMemoryResize -- an atomic.Pointer because the resize-dispatch path
// (API/cron-triggered) and the monitor tick (completePendingK8sMemoryResize) can run on different
// goroutines.
func (server *ServerMonitor) GetPendingK8sMemoryResize() *K8sMemoryResizeState {
	return server.pendingK8sMemoryResize.Load()
}

func (server *ServerMonitor) SetPendingK8sMemoryResize(s *K8sMemoryResizeState) {
	server.pendingK8sMemoryResize.Store(s)
	server.syncPendingK8sMemoryResizeToCluster(s)
}

// syncPendingK8sMemoryResizeToCluster mirrors every pendingK8sMemoryResize mutation into
// Cluster.k8sPendingMemoryResizes, keyed by server.Id (stable across a ServerMonitor recreation)
// so the state survives newServerList() rebuilding every *ServerMonitor from scratch.
func (server *ServerMonitor) syncPendingK8sMemoryResizeToCluster(s *K8sMemoryResizeState) {
	if server.ClusterGroup == nil || server.Id == "" {
		return
	}
	if s == nil {
		server.ClusterGroup.k8sPendingMemoryResizes.Delete(server.Id)
		return
	}
	server.ClusterGroup.k8sPendingMemoryResizes.Store(server.Id, s)
}

// markPendingK8sMemoryResizeObserved records that the exact operation identified by the pending
// pointer the caller loaded has been seen genuinely in flight: a compare-and-swap, so a newer
// target from a concurrent dispatch is never overwritten with a stale Observed flag. Returns the
// now-current pending state (the updated copy, a newer one, or nil if it was concurrently cleared).
func (server *ServerMonitor) markPendingK8sMemoryResizeObserved(pending *K8sMemoryResizeState) *K8sMemoryResizeState {
	if pending.Observed {
		return pending
	}
	updated := *pending
	updated.Observed = true
	if server.pendingK8sMemoryResize.CompareAndSwap(pending, &updated) {
		server.syncPendingK8sMemoryResizeToCluster(&updated)
		return &updated
	}
	return server.pendingK8sMemoryResize.Load()
}

// clearPendingK8sMemoryResizeIfSame clears the pending state ONLY if it is still the exact
// operation the caller loaded (pointer identity).
func (server *ServerMonitor) clearPendingK8sMemoryResizeIfSame(pending *K8sMemoryResizeState) {
	if server.pendingK8sMemoryResize.CompareAndSwap(pending, nil) {
		server.syncPendingK8sMemoryResizeToCluster(nil)
	}
}

// restorePendingK8sMemoryResize restores a pending native Kubernetes Pod memory resize onto a
// freshly (re)constructed ServerMonitor from Cluster.k8sPendingMemoryResizes, keyed by server.Id
// (newServerMonitor, srv.go). Observed is reset to false: this process instance never itself
// witnessed the resize in flight, so the patch-just-issued race guard applies again from scratch.
// StartedAt is kept as-is so the original k8sResizeConfirmTimeout budget is not silently extended
// by a reload.
func (cluster *Cluster) restorePendingK8sMemoryResize(server *ServerMonitor) {
	v, ok := cluster.k8sPendingMemoryResizes.Load(server.Id)
	if !ok {
		return
	}
	restored, isState := v.(*K8sMemoryResizeState)
	if !isState || restored == nil {
		return
	}
	resumed := *restored
	resumed.Observed = false
	server.pendingK8sMemoryResize.Store(&resumed)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
		"restored pending Kubernetes Pod memory resize for %s across monitor recreation (target=%dMi)", server.Name, resumed.TargetMB)
}

// k8sResizeHandle is the server a Pod resize acts on.
type k8sResizeHandle struct {
	cluster *Cluster
	server  *ServerMonitor
}

func (h k8sResizeHandle) Name() string                       { return h.server.Name }
func (h k8sResizeHandle) URL() string                        { return h.server.URL }
func (h k8sResizeHandle) Pending() *K8sMemoryResizeState     { return h.server.GetPendingK8sMemoryResize() }
func (h k8sResizeHandle) SetPending(s *K8sMemoryResizeState) { h.server.SetPendingK8sMemoryResize(s) }
func (h k8sResizeHandle) ClearPendingIfSame(p *K8sMemoryResizeState) {
	h.server.clearPendingK8sMemoryResizeIfSame(p)
}
func (h k8sResizeHandle) SetRestartCookie() { h.server.SetRestartCookie() }
func (h k8sResizeHandle) ApplyConfirmedGrow() {
	h.cluster.applyConfirmedMemoryGrow(h.server, ResizeYes)
}

func (h k8sResizeHandle) MarkPendingObserved(p *K8sMemoryResizeState) *K8sMemoryResizeState {
	return h.server.markPendingK8sMemoryResizeObserved(p)
}

func (h k8sResizeHandle) LogResize(memory, grow, applied bool) {
	kind := resizeCPU
	if memory {
		kind = resizeMemory
	}
	h.cluster.logResize(h.server, kind, grow, applied, ResizeYes, nil)
}

// k8sResizer implements ResourceResizer via the Kubernetes Pod resize subresource. Only selected
// by resourceResizer() when prov-db-docker-run-args-limit gave the DB container a fixed
// Requests/Limits baseline to resize from (k8sbackend.DatabaseContainerResources).
type k8sResizer struct{ cluster *Cluster }

func (r k8sResizer) CanConfigResize(server *ServerMonitor, grow bool) (ResizeFeasibility, error) {
	return r.cluster.RunDynamicResourceCanChangeScript(server, grow)
}

// ConfigResize patches the Pod resize subresource and returns immediately: confirmation is pending
// (completePendingK8sMemoryResize on the monitor tick), never reported applied here. A missing API
// client falls back to the restart-cookie path immediately.
func (r k8sResizer) ConfigResize(server *ServerMonitor, grow bool) (bool, error) {
	cluster := r.cluster
	client, err := cluster.K8SConnectAPI()
	if err != nil {
		server.SetRestartCookie()
		return false, err
	}
	return cluster.k8sResizeWithClient(client, server, grow)
}

// ConfigResizeApp: the Pod resize targets a database server's Pod; an app keeps its reprovision
// until its Pod carries the same resources pair.
func (r k8sResizer) ConfigResizeApp(app *App, grow bool) (bool, error) {
	return false, nil
}

// ResizeAppDisk: no live PVC expansion yet; the app keeps its reprovision.
func (r k8sResizer) ResizeAppDisk(app *App, gb int) (bool, error) { return false, nil }

// ResizeDisk: PVC expansion is a later step (grow-only, storage-class dependent); until then a disk
// change on Kubernetes schedules a reprovision.
func (r k8sResizer) ResizeDisk(server *ServerMonitor, gb int) (bool, error) {
	r.cluster.LogModulePrintf(r.cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
		"no live PVC expansion yet, scheduling reprovision on %s for the disk", server.URL)
	server.SetReprovCookieFor(ReprovReasonDiskSize)
	return false, nil
}

func (cluster *Cluster) k8sResizeWithClient(client kubernetes.Interface, server *ServerMonitor, grow bool) (bool, error) {
	return cluster.k8sBackend().Resize(client, k8sResizeHandle{cluster, server}, cluster.describeContainerResources(), grow)
}

// completePendingK8sMemoryResize is the monitor-tick reconciliation for a pending native
// Kubernetes Pod memory resize: a single bounded API call, or a no-op when nothing is pending (F2:
// never burdens the monitor).
func (cluster *Cluster) completePendingK8sMemoryResize(server *ServerMonitor) {
	if server == nil || server.GetPendingK8sMemoryResize() == nil {
		return
	}
	if server.State == stateFailed || server.State == stateUnconn {
		return
	}
	client, err := cluster.K8SConnectAPI()
	if err != nil {
		if pending := server.GetPendingK8sMemoryResize(); pending != nil && time.Since(pending.StartedAt) > k8sResizeConfirmTimeout {
			cluster.k8sCompletePendingMemoryResizeWithClient(nil, server, "Kubernetes API unreachable")
		}
		return
	}
	cluster.k8sCompletePendingMemoryResizeWithClient(client, server, "")
}

func (cluster *Cluster) k8sCompletePendingMemoryResizeWithClient(client kubernetes.Interface, server *ServerMonitor, forceFailReason string) {
	cluster.k8sBackend().CompletePendingResize(client, k8sResizeHandle{cluster, server}, forceFailReason)
}
