// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/credstore"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	k8sbackend "github.com/signal18/replication-manager/plugins/orchestrators/kubernetes"
	"github.com/signal18/replication-manager/utils/state"
	appsv1 "k8s.io/api/apps/v1"
	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/client-go/kubernetes"
)

// k8sOrchestrator is the Kubernetes backend of the Orchestrator interface. Migration step 1:
// every method calls the K8S* method of prov_k8s*.go as prov.go calls it today. The
// operations Kubernetes lacks today (freeze, the service image, the working node, the app
// services, the Secret removal, a shell in the pod) answer ErrOrchestratorNotSupported; the
// design's matrix lists which are to write.
type k8sOrchestrator struct {
	unsupportedOrchestrator
	cluster *Cluster
	name    string
}

var _ Orchestrator = (*k8sOrchestrator)(nil)

func newK8sOrchestrator(cluster *Cluster, name string) *k8sOrchestrator {
	o := &k8sOrchestrator{cluster: cluster, name: name}
	o.unsupportedOrchestrator.orch = o
	return o
}

func (o *k8sOrchestrator) Name() string { return o.name }
func (o *k8sOrchestrator) Type() string { return config.ConstOrchestratorKubernetes }

func (o *k8sOrchestrator) Traits() OrchestratorTraits {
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
		HasTerminal:         false,
		HasAtomicRestart:    true,
		DefinitionReplaces:  true,
		// a PVC keeps the owner its storage class gives it without prov-db-volume-uid
		VolumeOwnedByStorage: true,
	}
}

func (o *k8sOrchestrator) Layout(server *ServerMonitor) ServiceLayout {
	return o.cluster.databaseLayout(server)
}

func (o *k8sOrchestrator) ProxyLayout(prx DatabaseProxy) ServiceLayout {
	return o.cluster.proxyLayout(prx)
}

// Check lists the nodes: the kubeconfig loads and the API server answers.
func (o *k8sOrchestrator) Check() error {
	_, err := o.Nodes()
	return err
}

func (o *k8sOrchestrator) Nodes() ([]Agent, error) { return o.cluster.K8SGetNodes() }

func (o *k8sOrchestrator) Storages() ([]Storage, error) {
	classes, err := o.cluster.K8SGetStorageClasses()
	if err != nil {
		return nil, err
	}
	storages := make([]Storage, 0, len(classes))
	for _, class := range classes {
		storages = append(storages, Storage{Name: class, Type: "storageclass"})
	}
	return storages, nil
}

// The Service of the Kubernetes backend: each method resolves the description to its service
// (serviceOf) and calls what the per-kind method of the same action called. No app service, no
// freeze, no proxy definition refresh: not supported.

func (o *k8sOrchestrator) Provision(d ServiceDescription) error {
	ref := o.cluster.serviceOf(d)
	switch d.Kind {
	case orchestrators.KindDatabase:
		return o.cluster.K8SProvisionDatabaseService(ref.server)
	case orchestrators.KindProxy:
		return o.cluster.K8SProvisionProxyService(ref.proxy)
	}
	return o.unsupportedOrchestrator.Provision(d)
}

func (o *k8sOrchestrator) Unprovision(d ServiceDescription) error {
	ref := o.cluster.serviceOf(d)
	switch d.Kind {
	case orchestrators.KindDatabase:
		return o.cluster.K8SUnprovisionDatabaseService(ref.server)
	case orchestrators.KindProxy:
		return o.cluster.K8SUnprovisionProxyService(ref.proxy)
	}
	return o.unsupportedOrchestrator.Unprovision(d)
}

func (o *k8sOrchestrator) Start(d ServiceDescription, node string) error {
	ref := o.cluster.serviceOf(d)
	switch d.Kind {
	case orchestrators.KindDatabase:
		return o.cluster.K8SStartDatabaseService(ref.server)
	case orchestrators.KindProxy:
		return o.cluster.K8SStartProxyService(ref.proxy)
	}
	return o.unsupportedOrchestrator.Start(d, node)
}

func (o *k8sOrchestrator) Stop(d ServiceDescription, node string) error {
	ref := o.cluster.serviceOf(d)
	switch d.Kind {
	case orchestrators.KindDatabase:
		return o.cluster.K8SStopDatabaseService(ref.server)
	case orchestrators.KindProxy:
		return o.cluster.K8SStopProxyService(ref.proxy)
	}
	return o.unsupportedOrchestrator.Stop(d, node)
}

// Restart is the rolling pod replacement prov.go uses for a Kubernetes database restart; node
// and rid have no meaning there.
func (o *k8sOrchestrator) Restart(d ServiceDescription, node string, rid string) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.unsupportedOrchestrator.Restart(d, node, rid)
	}
	return o.cluster.K8SForceRepullDatabaseService(o.cluster.serviceOf(d).server)
}

// Refresh: a database's image and pull policy (RefreshImage), and today's Deployment update for
// its definition (the image and its pull policy, not the full pod spec: #1775 lists the full
// spec as the gap to write), KeepImage kept by the backend's own patch.
func (o *k8sOrchestrator) Refresh(d ServiceDescription, how Refresh) error {
	if d.Kind == orchestrators.KindDatabase && !how.Inert {
		server := o.cluster.serviceOf(d).server
		switch how.Scope {
		case orchestrators.RefreshImage:
			return o.cluster.K8SUpdateDatabaseServiceConfig(server, how.ForcePull)
		case orchestrators.RefreshDefinition:
			return o.cluster.k8sUpdateDatabaseServiceConfigKeepImage(server, how.KeepImage)
		}
	}
	return o.unsupportedOrchestrator.Refresh(d, how)
}

// Resize: the Pod resize patch carries the whole prov-db-* pair, so the cpu step lands with it;
// confirmation is asynchronous (completePendingK8sMemoryResize on the tick).
func (o *k8sOrchestrator) Resize(d ServiceDescription) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.unsupportedOrchestrator.Resize(d)
	}
	server := o.cluster.serviceOf(d).server
	if _, err := o.cluster.resourceResizer().ConfigResize(server, d.Resources.Grow); err != nil {
		return fmt.Errorf("Live cpu Pod resize failed on %s (DB tuning applied, container cap unchanged): %s", server.URL, err)
	}
	return nil
}

func (o *k8sOrchestrator) SecretStore() orchestratorStore { return o.cluster.k8sStore() }

// ServerSecretStore is the Secret repman-system in namespace.
func (o *k8sOrchestrator) ServerSecretStore(plugin string, namespace string) (credstore.StoreWriter, error) {
	if plugin != config.ConstSecretKvPluginKubernetes {
		return nil, errServerStoreOrchestrator
	}
	return &k8sStore{Backend: o.cluster.k8sBackend(), Namespace: namespace, Secret: config.ConstSecretKvKubernetesServerSecret, Prefixed: true, Timeout: o.cluster.storeTimeout}, nil
}

// InitCredentials: the init containers' API auth header (k8sAPIAuthHeaderValue) and the jobs key.
func (o *k8sOrchestrator) InitCredentials() []initCredential {
	return []initCredential{
		{key: k8sSecretKeyAPIAuthHeader, value: k8sAPIAuthHeaderValue(o.cluster), onlyIfPresent: true},
		o.cluster.jobsKeyCredential(),
	}
}

// FollowAdminPassword queues the API auth header the new password gives, when there is one.
func (o *k8sOrchestrator) FollowAdminPassword(password string) error {
	if header := k8sAPIAuthHeaderValue(o.cluster); header != "" {
		o.cluster.queueOrchestrator(k8sSecretKeyAPIAuthHeader, header)
	}
	return nil
}

// RunsJobsContainer: every database Deployment carries the jobs container.
func (o *k8sOrchestrator) RunsJobsContainer() bool { return true }

// DatabaseResizer is the in-place Pod resize (prov_k8s_resize.go), memory and cpu in one patch,
// selected only when the Pod carries the Requests == Limits pair (prov-db-docker-run-args-limit,
// k8sDatabaseContainerResources): an uncapped Pod has nothing to resize and keeps the
// script/restart path.
func (o *k8sOrchestrator) DatabaseResizer() (ResourceResizer, error) {
	if o.cluster.Conf.ProvDBDockerRunArgsLimit {
		return k8sResizer{o.cluster}, nil
	}
	return scriptResizer{o.cluster}, nil
}

// ServiceDomain: the headless Service's per-pod domain with prov-net-cni, none without (a bare
// Service name resolves to a ClusterIP).
func (o *k8sOrchestrator) ServiceDomain(clusterName string) (string, error) {
	if o.cluster.Conf.ProvNetCNI {
		return "." + k8sHeadlessServiceName + "." + clusterName + ".svc." + k8sClusterDomain(o.cluster), nil
	}
	return "", nil
}

func (o *k8sOrchestrator) RotateDatabasePassword(password string) error {
	client, err := o.cluster.K8SConnectAPI()
	if err != nil {
		o.cluster.LogModulePrintf(o.cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "ProvisionRotatePasswords error: Cannot init Kubernetes client API %s ", err)
		return err
	}
	return o.cluster.k8sRotatePasswordsWithClient(client, password)
}

// The adapter of plugins/orchestrators/kubernetes: the settings the backend reads, copied at each
// call, its logger, and the cluster methods the API, the server package and the tests call,
// each a thin wrapper of the backend.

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

// k8sSettings are the settings the backend reads, copied now.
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

// k8sProxySettings adds the proxies' computed values: the ProxySQL image (from the databases'
// versions) and the MaxScale config flavour.
func (cluster *Cluster) k8sProxySettings() k8sbackend.Settings {
	s := cluster.k8sSettings()
	s.ProxysqlImage = cluster.ProxysqlImage()
	s.MaxscalePinloki = cluster.MaxscaleUsesPinloki()
	return s
}

// k8sDatabaseSettings add the per-pod domain the database servers are known by (GetDomain).
func (cluster *Cluster) k8sDatabaseSettings() k8sbackend.Settings {
	s := cluster.k8sSettings()
	s.Domain = cluster.GetDomain()
	return s
}

// k8sLog is the orchestrator module's logger the backend writes with.
func (cluster *Cluster) k8sLog(level string, format string, args ...interface{}) {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, level, format, args...)
}

// k8sBackend is the backend of one call.
func (cluster *Cluster) k8sBackend() *k8sbackend.Backend {
	return k8sbackend.New(cluster.k8sSettings(), cluster.k8sLog)
}

func (cluster *Cluster) k8sDatabaseBackend() *k8sbackend.Backend {
	return k8sbackend.New(cluster.k8sDatabaseSettings(), cluster.k8sLog)
}

func (cluster *Cluster) k8sProxyBackend() *k8sbackend.Backend {
	return k8sbackend.New(cluster.k8sProxySettings(), cluster.k8sLog)
}

// k8sBackendWith is the backend of one call on the given client (a test's fake clientset, or the
// one a caller already holds).
func (cluster *Cluster) k8sBackendWith(client kubernetes.Interface) *k8sbackend.Backend {
	b := cluster.k8sBackend()
	b.Client = client
	return b
}

func (cluster *Cluster) k8sProxyBackendWith(client kubernetes.Interface) *k8sbackend.Backend {
	b := cluster.k8sProxyBackend()
	b.Client = client
	return b
}

// K8SConnectAPI builds the Kubernetes clientset from kube-config (the regression tests use it).
func (cluster *Cluster) K8SConnectAPI() (*kubernetes.Clientset, error) {
	return cluster.k8sBackend().ConnectAPI()
}

var k8sAgentFromNode = k8sbackend.AgentFromNode

func (cluster *Cluster) k8sNodesFromClient(client kubernetes.Interface) ([]Agent, error) {
	agents, hostnameLabels, err := cluster.k8sBackend().NodesFromClient(client)
	if err != nil {
		return nil, err
	}
	cluster.k8sNodeHostnameLabelsMu.Lock()
	cluster.k8sNodeHostnameLabels = hostnameLabels
	cluster.k8sNodeHostnameLabelsMu.Unlock()
	return agents, nil
}

func (cluster *Cluster) K8SGetNodes() ([]Agent, error) {
	client, err := cluster.k8sBackend().Connect()
	if err != nil {
		return nil, err
	}
	return cluster.k8sNodesFromClient(client)
}

// k8sHostnameLabel returns the cached "kubernetes.io/hostname" label value for a node (populated
// by the last K8SGetNodes/nodes-list call), falling back to nodeName if it was never captured
// (e.g. no nodes/list has run yet) or the node reported no such label. This avoids a per-node
// nodes/get call -- a least-privilege RBAC setup that grants nodes/list but not nodes/get still
// gets correct NodeSelector placement.
func (cluster *Cluster) k8sHostnameLabel(nodeName string) string {
	cluster.k8sNodeHostnameLabelsMu.RLock()
	label, ok := cluster.k8sNodeHostnameLabels[nodeName]
	cluster.k8sNodeHostnameLabelsMu.RUnlock()
	if ok && label != "" {
		return label
	}
	return nodeName
}

func (cluster *Cluster) k8sStorageClassesFromClient(client kubernetes.Interface) ([]string, error) {
	return cluster.k8sBackend().StorageClassesFromClient(client)
}

func (cluster *Cluster) K8SGetStorageClasses() ([]string, error) {
	client, err := cluster.k8sBackend().Connect()
	if err != nil {
		return nil, err
	}
	return cluster.k8sStorageClassesFromClient(client)
}

// K8SDatabaseManifests are the live objects of a database service (the API's viewer).
type K8SDatabaseManifests = k8sbackend.DatabaseManifests

var k8sManifestYAMLOrError = k8sbackend.ManifestYAMLOrError

func (cluster *Cluster) k8sDatabaseManifestsFromClient(client kubernetes.Interface, s *ServerMonitor) K8SDatabaseManifests {
	return cluster.k8sBackend().DatabaseManifestsFromClient(client, s.Name)
}

func (cluster *Cluster) K8SGetDatabaseManifests(s *ServerMonitor) K8SDatabaseManifests {
	return cluster.k8sBackend().GetDatabaseManifests(s.Name)
}

// The names of the backend the cluster's code and tests use.
const (
	k8sHeadlessServiceName         = k8sbackend.HeadlessServiceName
	k8sRoleLabel                   = k8sbackend.RoleLabel
	k8sRoleDB                      = k8sbackend.RoleDB
	k8sConfPersistSubPath          = k8sbackend.ConfPersistSubPath
	k8sInitPersistSubPath          = k8sbackend.InitPersistSubPath
	k8sPVCLayoutAnnotation         = k8sbackend.PVCLayoutAnnotation
	k8sPVCLayoutServiceDirsValue   = k8sbackend.PVCLayoutServiceDirsValue
	k8sPVCLayoutLegacyValue        = k8sbackend.PVCLayoutLegacyValue
	k8sSvcDataSubPath              = k8sbackend.SvcDataSubPath
	k8sSvcEtcMysqlSubPath          = k8sbackend.SvcEtcMysqlSubPath
	k8sSvcInitSubPath              = k8sbackend.SvcInitSubPath
	k8sLayoutLegacy                = k8sbackend.LayoutLegacy
	k8sLayoutServiceDirs           = k8sbackend.LayoutServiceDirs
	k8sSecretKeyRootPassword       = k8sbackend.SecretKeyRootPassword
	k8sSecretKeyAPIAuthHeader      = k8sbackend.SecretKeyAPIAuthHeader
	k8sSecretKeyJobsKey            = k8sbackend.SecretKeyJobsKey
	k8sJobsKeyVolumeName           = k8sbackend.JobsKeyVolumeName
	k8sJobsKeyDir                  = k8sbackend.JobsKeyDir
	k8sInitCLIPath                 = k8sbackend.InitCLIPath
	k8sAPICallTimeout              = k8sbackend.APICallTimeout
	k8sProxyTypeLabel              = k8sbackend.ProxyTypeLabel
	k8sProxyConfPersistSubPath     = k8sbackend.ProxyConfPersistSubPath
	k8sProxySSLPersistSubPath      = k8sbackend.ProxySSLPersistSubPath
	k8sHaproxyConfPersistSubPath   = k8sbackend.HaproxyConfPersistSubPath
	k8sMaxscaleConfPersistSubPath  = k8sbackend.MaxscaleConfPersistSubPath
	k8sMaxscaleConfPersistDir      = k8sbackend.MaxscaleConfPersistDir
	k8sMaxscaleCachePersistSubPath = k8sbackend.MaxscaleCachePersistSubPath
)

type (
	k8sPVCLayout          = k8sbackend.PVCLayout
	k8sProxyPortSpec      = k8sbackend.ProxyPortSpec
	k8sProxyNameCollision = k8sbackend.ProxyNameCollision
)

var (
	k8sConfiguredPVCLayout           = k8sbackend.ConfiguredPVCLayout
	k8sPVCLayoutOf                   = k8sbackend.PVCLayoutOf
	k8sClusterSecretName             = k8sbackend.ClusterSecretName
	k8sDatabasePVCName               = k8sbackend.DatabasePVCName
	k8sDatabaseVolumeName            = k8sbackend.DatabaseVolumeName
	k8sDatabaseRunVolumeName         = k8sbackend.DatabaseRunVolumeName
	k8sDiskQuantity                  = k8sbackend.DiskQuantity
	k8sDatadirChown                  = k8sbackend.DatadirChown
	k8sDBJobsContainerName           = k8sbackend.DBJobsContainerName
	k8sInitUsesJobsKey               = k8sbackend.InitUsesJobsKey
	k8sProxyDeploymentName           = k8sbackend.ProxyDeploymentName
	k8sLegacyProxyDeploymentName     = k8sbackend.LegacyProxyDeploymentName
	k8sProxyPVCName                  = k8sbackend.ProxyPVCName
	k8sProxyVolumeName               = k8sbackend.ProxyVolumeName
	k8sProxyTypeHasPersistentStorage = k8sbackend.ProxyTypeHasPersistentStorage
	k8sDockerParityUlimitShellPrefix = k8sbackend.DockerParityUlimitShellPrefix
	k8sUnsupportedProxyTypeErr       = k8sbackend.UnsupportedProxyTypeErr
	k8sSupportedProxyTypes           = k8sbackend.SupportedProxyTypes
)

// The database render: the description of the server, translated by the backend.

func k8sImagePullPolicy(cluster *Cluster) apiv1.PullPolicy {
	return cluster.k8sBackend().ImagePullPolicy()
}

func k8sDBAllocatorEnv(cluster *Cluster) []apiv1.EnvVar {
	return k8sbackend.DBAllocatorEnv(cluster.describeDatabaseBaseForKubernetes(nil).Database)
}

func (cluster *Cluster) k8sDiskQuantityOrDefault(setting, value string) resource.Quantity {
	return cluster.k8sBackend().DiskQuantityOrDefault(setting, value)
}

func (cluster *Cluster) k8sDatabasePVC(s *ServerMonitor) *apiv1.PersistentVolumeClaim {
	return cluster.k8sBackend().DatabasePVC(s.Name)
}

func (cluster *Cluster) k8sEnsureNamespace(client kubernetes.Interface, name string) {
	cluster.k8sBackend().EnsureNamespace(client, name)
}

func (cluster *Cluster) k8sEnsureHeadlessService(client kubernetes.Interface, port int) {
	cluster.k8sBackend().EnsureHeadlessService(client, port)
}

// k8sDatabaseDeployment renders the legacy PVC layout only, the Deployment this function produced
// before #2395, and is the reference the tests compare the other layouts with. Provisioning
// renders the layout k8sEnsureDatabasePVC read from the claim.
func (cluster *Cluster) k8sDatabaseDeployment(s *ServerMonitor, port int, nodeHostnameLabel string) *appsv1.Deployment {
	return cluster.k8sDatabaseDeploymentWithLayout(s, port, nodeHostnameLabel, k8sLayoutLegacy)
}

func (cluster *Cluster) k8sDatabaseDeploymentWithLayout(s *ServerMonitor, port int, nodeHostnameLabel string, layout k8sPVCLayout) *appsv1.Deployment {
	return cluster.k8sDatabaseBackend().DatabaseDeployment(cluster.describeDatabaseForKubernetes(s), port, nodeHostnameLabel, layout)
}

func (cluster *Cluster) k8sDBIdentity() (db *apiv1.SecurityContext, chown string, jobs *apiv1.SecurityContext) {
	return k8sbackend.DBIdentity(cluster.describeDatabaseBaseForKubernetes(nil))
}

func (cluster *Cluster) k8sDatabaseMemoryMiB() (int, bool) {
	return k8sbackend.DatabaseMemoryMiB(cluster.describeContainerResources())
}

func (cluster *Cluster) k8sDatabaseCPUTargetMilli() (int64, bool) {
	return k8sbackend.DatabaseCPUTargetMilli(cluster.describeContainerResources())
}

func (cluster *Cluster) k8sDatabaseContainerResources() apiv1.ResourceRequirements {
	return k8sbackend.DatabaseContainerResources(cluster.describeContainerResources())
}

func (cluster *Cluster) k8sDBJobsContainerResources() apiv1.ResourceRequirements {
	return k8sbackend.DBJobsContainerResources()
}

func (cluster *Cluster) k8sAddEnginesBundle(dep *appsv1.Deployment, s *ServerMonitor) {
	cluster.k8sBackend().AddEnginesBundle(dep, cluster.describeDatabaseForKubernetes(s))
}

func (cluster *Cluster) k8sAddXtrabackupBundle(dep *appsv1.Deployment, s *ServerMonitor) {
	cluster.k8sBackend().AddXtrabackupBundle(dep, cluster.describeDatabaseForKubernetes(s))
}

// k8sJobsKeyInUse says whether the database Deployment maps the jobs key: as OpenSVC, when
// replication-manager has a persistent key.
func (cluster *Cluster) k8sJobsKeyInUse() bool { return cluster.GetJobsKey() != "" }

func (cluster *Cluster) k8sAddJobsKey(dep *appsv1.Deployment, s *ServerMonitor) {
	cluster.k8sBackend().AddJobsKey(dep, cluster.describeDatabaseForKubernetes(s))
}

func (cluster *Cluster) k8sJobsKeyVolume() apiv1.Volume { return cluster.k8sBackend().JobsKeyVolume() }

func (cluster *Cluster) k8sDeploymentInEffect(client kubernetes.Interface, created *appsv1.Deployment, name string, alreadyExists bool) *appsv1.Deployment {
	return cluster.k8sBackend().DeploymentInEffect(client, created, name, alreadyExists)
}

func (cluster *Cluster) k8sAdminGrantWarning(s *ServerMonitor, dep *appsv1.Deployment) string {
	return cluster.k8sBackend().AdminGrantWarning(s.Name, dep)
}

// The proxies: the description of the proxy, translated by the backend.

func k8sProxyCluster(prx DatabaseProxy) *Cluster { return ClusterOf(prx.GetCluster()) }

func (cluster *Cluster) k8sProxyImage(prx DatabaseProxy) (string, error) {
	return cluster.k8sProxyBackend().ProxyImage(cluster.describeProxyForKubernetes(prx))
}

func k8sProxyPortSpecs(prx DatabaseProxy) ([]k8sProxyPortSpec, error) {
	cl := k8sProxyCluster(prx)
	return cl.k8sProxyBackend().ProxyPortSpecs(cl.describeProxyForKubernetes(prx))
}

func k8sProxyContainerPorts(prx DatabaseProxy) ([]apiv1.ContainerPort, error) {
	cl := k8sProxyCluster(prx)
	return cl.k8sProxyBackend().ProxyContainerPorts(cl.describeProxyForKubernetes(prx))
}

func k8sProxyServicePorts(prx DatabaseProxy) ([]apiv1.ServicePort, error) {
	cl := k8sProxyCluster(prx)
	return cl.k8sProxyBackend().ProxyServicePorts(cl.describeProxyForKubernetes(prx))
}

func k8sProxyServiceName(prx DatabaseProxy) string { return prx.GetName() }

func k8sMaxscaleBootstrapCommand(cluster *Cluster, prx DatabaseProxy) ([]string, []apiv1.EnvVar) {
	return cluster.k8sProxyBackend().MaxscaleBootstrapCommand(cluster.describeProxyForKubernetes(prx))
}

func (cluster *Cluster) k8sProxyPVC(prx DatabaseProxy) *apiv1.PersistentVolumeClaim {
	return cluster.k8sProxyBackend().ProxyPVC(cluster.describeProxyForKubernetes(prx))
}

func (cluster *Cluster) k8sProxyDeployment(prx DatabaseProxy) (*appsv1.Deployment, error) {
	return cluster.k8sProxyBackend().ProxyDeployment(cluster.describeProxyForKubernetes(prx))
}

func (cluster *Cluster) k8sProxyService(prx DatabaseProxy) (*apiv1.Service, error) {
	return cluster.k8sProxyBackend().ProxyService(cluster.describeProxyForKubernetes(prx))
}

func (cluster *Cluster) k8sProxyNameOwnedByDifferentType(client kubernetes.Interface, prx DatabaseProxy) (*k8sProxyNameCollision, error) {
	return cluster.k8sProxyBackend().ProxyNameOwnedByDifferentType(client, cluster.describeProxyForKubernetes(prx))
}

func (cluster *Cluster) k8sWarnIfLegacyProxyDeploymentExists(client kubernetes.Interface) {
	cluster.k8sBackend().WarnIfLegacyProxyDeploymentExists(client)
}

// k8sProxyHandle is what the proxy provisioning asks the cluster: the states of a refused name,
// and the API auth header the init container logs in with.
type k8sProxyHandle struct {
	cluster *Cluster
	prx     DatabaseProxy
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

func (h k8sProxyHandle) PublishAuthHeader(client kubernetes.Interface) error {
	if authHeaderValue := k8sAPIAuthHeaderValue(h.cluster); authHeaderValue != "" {
		return h.cluster.k8sPatchSecretValues(client, map[string]string{k8sSecretKeyAPIAuthHeader: authHeaderValue})
	}
	return nil
}

func (cluster *Cluster) k8sProvisionProxyServiceWithClient(client kubernetes.Interface, prx DatabaseProxy) error {
	return cluster.k8sProxyBackend().ProvisionProxy(client, cluster.describeProxyForKubernetes(prx), k8sProxyHandle{cluster: cluster, prx: prx})
}

func (cluster *Cluster) K8SProvisionProxyService(prx DatabaseProxy) error {
	client, err := cluster.k8sBackend().Connect()
	if err != nil {
		return err
	}
	return cluster.k8sProvisionProxyServiceWithClient(client, prx)
}

func (cluster *Cluster) k8sUnprovisionProxyServiceWithClient(client kubernetes.Interface, prx DatabaseProxy) error {
	return cluster.k8sBackend().UnprovisionProxy(client, cluster.describeProxyForKubernetes(prx))
}

func (cluster *Cluster) K8SUnprovisionProxyService(prx DatabaseProxy) error {
	client, err := cluster.k8sBackend().Connect()
	if err != nil {
		return err
	}
	return cluster.k8sUnprovisionProxyServiceWithClient(client, prx)
}

func (cluster *Cluster) k8sStopProxyServiceWithClient(client kubernetes.Interface, name string) error {
	return cluster.k8sBackend().StopProxyDeployment(client, name)
}

func (cluster *Cluster) K8SStopProxyService(prx DatabaseProxy) error {
	return cluster.k8sBackend().StopProxy(cluster.describeProxyForKubernetes(prx))
}

func (cluster *Cluster) k8sStartProxyServiceWithClient(client kubernetes.Interface, name string) error {
	return cluster.k8sBackend().StartProxyDeployment(client, name)
}

func (cluster *Cluster) K8SStartProxyService(prx DatabaseProxy) error {
	return cluster.k8sBackend().StartProxy(cluster.describeProxyForKubernetes(prx))
}

// The database lifecycle, the secrets, the resource sensor and the live resize: the cluster's part
// of each (its states, cookies, credentials and waits) around the backend's calls.

const (
	k8sLifecycleWaitTimeout                = k8sbackend.LifecycleWaitTimeout
	k8sRolloutCompleteTimeout              = k8sbackend.RolloutCompleteTimeout
	k8sRolloutPollInterval                 = k8sbackend.RolloutPollInterval
	k8sResizeConfirmTimeout                = k8sbackend.ResizeConfirmTimeout
	k8sResourceSensorCheckEveryNHeartbeats = k8sbackend.ResourceSensorCheckEveryNHeartbeats
	// k8sResourceSensorFreshnessWindow is how stale the last successful DBU reading may be before
	// the sensor is considered not actually delivering data: one notion of "stale" for every
	// orchestrator.
	k8sResourceSensorFreshnessWindow = resourceSensorFreshnessWindow
	k8sSensorHealthy                 = k8sbackend.SensorHealthy
	k8sSensorUnconfirmed             = k8sbackend.SensorUnconfirmed
	k8sSensorBroken                  = k8sbackend.SensorBroken
)

type (
	k8sStore                = k8sbackend.Store
	k8sSensorRuntimeVerdict = k8sbackend.SensorRuntimeVerdict
	// K8sMemoryResizeState is a native Pod memory resize awaiting kubelet confirmation.
	K8sMemoryResizeState = k8sbackend.ResizeState
)

var (
	k8sContainerReady            = k8sbackend.ContainerReady
	k8sDeploymentLayoutOf        = k8sbackend.DeploymentLayoutOf
	k8sDeploymentPVCClaims       = k8sbackend.DeploymentPVCClaims
	k8sMemoryResourcesFragment   = k8sbackend.MemoryResourcesFragment
	k8sNoMemoryResourcesFragment = k8sbackend.NoMemoryResourcesFragment
	k8sDBJobsHasLegacyMemory     = k8sbackend.DBJobsHasLegacyMemory
	k8sRecreateStrategyPatch     = k8sbackend.RecreateStrategyPatch
	k8sPodContainerMemory        = k8sbackend.PodContainerMemory
	k8sPodContainerCPU           = k8sbackend.PodContainerCPU
	k8sMemoryResizeConfirmed     = k8sbackend.MemoryResizeConfirmed
	k8sResizeConfirmed           = k8sbackend.ResizeConfirmed
	k8sAppliedContainerLimit     = k8sbackend.AppliedContainerLimit
	k8sConfirmedContainerMemory  = k8sbackend.ConfirmedContainerMemory
)

// The secrets: the cluster's Secret holds the root password, the API auth header and the jobs
// key, written through the store writer (which keeps <KEY>_OLD) and reported to the credential
// stores (#2227 rule 7), never read back.

func (cluster *Cluster) k8sStore() *k8sStore {
	return &k8sStore{Backend: cluster.k8sBackend(), Namespace: cluster.Name, Secret: k8sClusterSecretName(cluster.Name), Timeout: cluster.storeTimeout}
}

// k8sPatchSecretValues creates or updates the cluster's shared Secret with the given key/value
// pairs (a merge Patch: any other key already on the Secret stays), then reports them to the
// credential stores.
func (cluster *Cluster) k8sPatchSecretValues(client kubernetes.Interface, values map[string]string) error {
	if err := cluster.k8sPatchSecretValuesRaw(context.TODO(), client, values); err != nil {
		return err
	}
	// the values set go to the credential stores, never read back (#2227 rule 7)
	for k, v := range values {
		cluster.reportOrchestratorSecret("env", k, v)
	}
	return nil
}

// k8sPatchSecretValuesRaw is k8sPatchSecretValues WITHOUT the report to the credential stores.
func (cluster *Cluster) k8sPatchSecretValuesRaw(ctx context.Context, client kubernetes.Interface, values map[string]string) error {
	return cluster.k8sPatchNamedSecretRaw(ctx, client, cluster.Name, k8sClusterSecretName(cluster.Name), values)
}

func (cluster *Cluster) k8sPatchNamedSecretRaw(ctx context.Context, client kubernetes.Interface, namespace, name string, values map[string]string) error {
	return cluster.k8sBackend().PatchNamedSecret(ctx, client, namespace, name, values)
}

// k8sEnsureDatabaseSecret writes MYSQL_ROOT_PASSWORD through the store writer, which keeps the
// superseded value in <KEY>_OLD (#2356), then the stores get the value (rule 7). It takes the
// password explicitly, so the rotation calls it with the freshly rotated value.
func (cluster *Cluster) k8sEnsureDatabaseSecret(client kubernetes.Interface, password string) error {
	if _, err := cluster.k8sStore().WriteWith(context.TODO(), client, []credstore.StoreItem{{
		Entry: orchestratorStoreEntry, Key: k8sSecretKeyRootPassword, Version: cluster.selfVersion(password),
	}}, cluster.storeTimeout()); err != nil {
		return err
	}
	cluster.reportOrchestratorSecret("env", k8sSecretKeyRootPassword, password)
	return nil
}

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

// k8sPublishJobsKey writes the jobs key into the cluster's Secret before a Deployment maps it, so
// that no Pod is ever created with a volume item the Secret does not hold. Through the Secret's
// store writer: an unchanged value is not written again and a changed one keeps the superseded
// value in JOBS_API_KEY_OLD. The key is derived, so it is not reported to the credential stores.
// Nothing without a persistent key. The value is never logged (F10).
func (cluster *Cluster) k8sPublishJobsKey(client kubernetes.Interface) error {
	key := cluster.GetJobsKey()
	if key == "" {
		return nil
	}
	if _, err := cluster.k8sStore().WriteWith(context.TODO(), client, []credstore.StoreItem{{
		Entry: orchestratorStoreEntry, Key: k8sSecretKeyJobsKey, Version: cluster.selfVersion(key),
	}}, cluster.storeTimeout()); err != nil {
		return fmt.Errorf("publish the jobs key: %w", err)
	}
	return nil
}

// k8sRotatePasswordsWithClient patches the cluster's shared Secret (k8sEnsureDatabaseSecret) with
// the freshly rotated password -- one Secret for the whole cluster, so a single patch here covers
// every server's Deployment. Without it, the dbjobs sidecar (which reads MYSQL_ROOT_PASSWORD as a
// live credential) would keep authenticating with the pre-rotation password indefinitely, and a
// future from-scratch reprovision would seed a fresh datadir with the wrong initial root password.
func (cluster *Cluster) k8sRotatePasswordsWithClient(client kubernetes.Interface, password string) error {
	if err := cluster.k8sEnsureDatabaseSecret(client, password); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "ProvisionRotatePasswords error: Cannot update Kubernetes secret: %s ", err)
		return err
	}
	return nil
}

// k8sDatabaseHandle is what the database provisioning asks the cluster while it runs.
type k8sDatabaseHandle struct {
	cluster *Cluster
	server  *ServerMonitor
}

func (h k8sDatabaseHandle) PublishSecrets(client kubernetes.Interface) error {
	cluster, s := h.cluster, h.server
	if err := cluster.k8sEnsureDatabaseSecret(client, s.Pass); err != nil {
		return err
	}
	// The jobs key (OpenSVC: openSVCPublishJobsKey) is in the Secret before any Deployment maps it; a monitor that
	// becomes active later repairs it (initCredentials).
	if err := cluster.k8sPublishJobsKey(client); err != nil {
		return err
	}
	// Written here at provision/reprovision; an admin password change afterward is followed by
	// followAdminPassword (cluster_user_rotate.go), as OpenSVC's REPLICATION_MANAGER_PASSWORD is.
	if authHeaderValue := k8sAPIAuthHeaderValue(cluster); authHeaderValue != "" {
		if err := cluster.k8sPatchSecretValues(client, map[string]string{k8sSecretKeyAPIAuthHeader: authHeaderValue}); err != nil {
			return err
		}
	}
	return nil
}

func (h k8sDatabaseHandle) VolumeLayout(serviceDirs bool) {
	h.cluster.warnDBRunAsVolumeMismatchFor(serviceDirs)
}

func (h k8sDatabaseHandle) NodeHostnameLabel() (string, error) {
	agent, err := h.cluster.GetDatabaseAgent(h.server)
	if err != nil {
		h.cluster.LogModulePrintf(h.cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not provision database  %s ", err)
		return "", err
	}
	return h.cluster.k8sHostnameLabel(agent.HostName), nil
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

// K8SProvisionDatabaseService provisions the server's Deployment, PVC and Services; the
// deployment carries a release, not a pointer (#1862).
func (cluster *Cluster) K8SProvisionDatabaseService(s *ServerMonitor) error {
	cluster.ResolveDatabaseImage(false)
	b := cluster.k8sDatabaseBackend()
	client, err := b.Connect()
	if err != nil {
		return err
	}
	return b.ProvisionDatabase(client, cluster.describeServiceIdentity(s), k8sDatabaseHandle{cluster: cluster, server: s})
}

func (cluster *Cluster) k8sWaitBeforeCreatingDeployment(client kubernetes.Interface, deployment *appsv1.Deployment, timeout, poll time.Duration) error {
	return cluster.k8sBackend().WaitBeforeCreatingDeployment(client, deployment, timeout, poll)
}

func (cluster *Cluster) k8sExistingDeploymentUsable(client kubernetes.Interface, name string) error {
	return cluster.k8sBackend().ExistingDeploymentUsable(client, name)
}

func (cluster *Cluster) k8sExistingDeploymentMatchesPVCLayout(client kubernetes.Interface, name, dbContainerName, pvcName string, pvcLayout k8sPVCLayout) error {
	return cluster.k8sBackend().ExistingDeploymentMatchesPVCLayout(client, name, dbContainerName, pvcName, pvcLayout)
}

func (cluster *Cluster) k8sEnsureDatabasePVC(client kubernetes.Interface, pvc *apiv1.PersistentVolumeClaim) (k8sPVCLayout, error) {
	return cluster.k8sBackend().EnsureDatabasePVC(client, pvc)
}

func (cluster *Cluster) k8sCurrentReplicaSet(ctx context.Context, client kubernetes.Interface, dep *appsv1.Deployment) (*appsv1.ReplicaSet, error) {
	return cluster.k8sBackend().CurrentReplicaSet(ctx, client, dep)
}

func (cluster *Cluster) k8sFindDatabasePod(ctx context.Context, client kubernetes.Interface, s *ServerMonitor) (*apiv1.Pod, error) {
	return cluster.k8sBackend().FindDatabasePod(ctx, client, s.Name)
}

func (cluster *Cluster) k8sPVCConsumers(client kubernetes.Interface, claims []string) ([]string, error) {
	return cluster.k8sBackend().PVCConsumers(client, claims)
}

func (cluster *Cluster) k8sWaitPVCConsumersGone(client kubernetes.Interface, claims []string, timeout, poll time.Duration) error {
	return cluster.k8sBackend().WaitPVCConsumersGone(client, claims, timeout, poll)
}

func (cluster *Cluster) k8sWaitPVCConsumersGoneUnless(client kubernetes.Interface, claims []string, timeout, poll time.Duration, superseded func() (bool, error)) (bool, error) {
	return cluster.k8sBackend().WaitPVCConsumersGoneUnless(client, claims, timeout, poll, superseded)
}

func (cluster *Cluster) k8sStopDatabaseServiceWithClient(client kubernetes.Interface, name string) error {
	return cluster.k8sBackend().StopDatabase(client, name)
}

func (cluster *Cluster) K8SStopDatabaseService(s *ServerMonitor) error {
	client, err := cluster.k8sBackend().Connect()
	if err != nil {
		return err
	}
	return cluster.k8sStopDatabaseServiceWithClient(client, s.Name)
}

func (cluster *Cluster) k8sStartDatabaseServiceWithClient(client kubernetes.Interface, name string) error {
	return cluster.k8sBackend().StartDatabase(client, name)
}

func (cluster *Cluster) k8sStartDatabaseServiceWithWait(client kubernetes.Interface, name string, timeout, poll time.Duration) error {
	return cluster.k8sBackend().StartDatabaseWithWait(client, name, timeout, poll)
}

func (cluster *Cluster) K8SStartDatabaseService(s *ServerMonitor) error {
	client, err := cluster.k8sBackend().Connect()
	if err != nil {
		return err
	}
	return cluster.k8sStartDatabaseServiceWithClient(client, s.Name)
}

func (cluster *Cluster) k8sGetDeploymentForResources(client kubernetes.Interface, name, action string) (*appsv1.Deployment, error) {
	return cluster.k8sBackend().GetDeploymentForResources(client, name, action)
}

func (cluster *Cluster) k8sContainerMemoryResourcesPatch(dep *appsv1.Deployment, name string) []map[string]interface{} {
	return k8sbackend.ContainerMemoryResourcesPatch(dep, name, cluster.describeContainerResources())
}

func (cluster *Cluster) k8sRestartDatabaseServiceWithClient(client kubernetes.Interface, name string) error {
	return cluster.k8sBackend().RestartDatabase(client, name, cluster.describeContainerResources())
}

func (cluster *Cluster) K8SRestartDatabaseService(s *ServerMonitor) error {
	client, err := cluster.k8sBackend().Connect()
	if err != nil {
		return err
	}
	return cluster.k8sRestartDatabaseServiceWithClient(client, s.Name)
}

func (cluster *Cluster) k8sWaitRolloutCompleteWithClient(client kubernetes.Interface, name string, timeout, pollInterval time.Duration) error {
	return cluster.k8sBackend().WaitRolloutComplete(client, name, timeout, pollInterval)
}

func (cluster *Cluster) K8SWaitRolloutComplete(s *ServerMonitor) error {
	client, err := cluster.k8sBackend().Connect()
	if err != nil {
		return err
	}
	return cluster.k8sWaitRolloutCompleteWithClient(client, s.Name, k8sRolloutCompleteTimeout, k8sRolloutPollInterval)
}

func (cluster *Cluster) k8sForceRepullDatabaseServiceWithClient(client kubernetes.Interface, name string) error {
	return cluster.k8sBackend().ForceRepullDatabase(client, name, cluster.describeContainerResources())
}

func (cluster *Cluster) K8SForceRepullDatabaseService(s *ServerMonitor) error {
	client, err := cluster.k8sBackend().Connect()
	if err != nil {
		return err
	}
	return cluster.k8sForceRepullDatabaseServiceWithClient(client, s.Name)
}

func (cluster *Cluster) k8sUpdateDatabaseServiceConfigWithClient(client kubernetes.Interface, name string, forcePull bool) error {
	return cluster.k8sUpdateDatabaseServiceConfigWithClientImage(client, name, forcePull, false)
}

// k8sUpdateDatabaseServiceConfigKeepImage is the rolling-restart entry: the Deployment is
// re-rendered with the image its main container runs today, not prov-db-image (#1861).
func (cluster *Cluster) k8sUpdateDatabaseServiceConfigKeepImage(s *ServerMonitor, keepImage bool) error {
	client, err := cluster.k8sBackend().Connect()
	if err != nil {
		return err
	}
	return cluster.k8sUpdateDatabaseServiceConfigWithClientImage(client, s.Name, false, keepImage)
}

func (cluster *Cluster) k8sUpdateDatabaseServiceConfigWithClientImage(client kubernetes.Interface, name string, forcePull bool, keepImage bool) error {
	return cluster.k8sBackend().UpdateDatabaseImage(client, name, cluster.deployImage(), cluster.describeContainerResources(), forcePull, keepImage)
}

// K8SUpdateDatabaseServiceConfig errors, including "not scaled to 0", if called while the
// Deployment still has live pods (see the Kubernetes ordering in RollingUpgrade,
// cluster/cluster_roll.go): unlike OpenSVC, where a service-config update is inert until the next
// container start.
func (cluster *Cluster) K8SUpdateDatabaseServiceConfig(s *ServerMonitor, forcePull bool) error {
	client, err := cluster.k8sBackend().Connect()
	if err != nil {
		return err
	}
	return cluster.k8sUpdateDatabaseServiceConfigWithClient(client, s.Name, forcePull)
}

func (cluster *Cluster) k8sUnprovisionDatabaseServiceWithClient(client kubernetes.Interface, name string) error {
	return cluster.k8sBackend().UnprovisionDatabase(client, name)
}

func (cluster *Cluster) k8sWaitDeploymentGone(client kubernetes.Interface, name string, timeout, poll time.Duration) error {
	return cluster.k8sBackend().WaitDeploymentGone(client, name, timeout, poll)
}

func (cluster *Cluster) k8sUnprovisionDatabaseServiceWithWait(client kubernetes.Interface, name string, timeout, poll time.Duration) error {
	return cluster.k8sBackend().UnprovisionDatabaseWithWait(client, name, timeout, poll)
}

// K8SUnprovisionDatabaseService removes the server's Deployment and Service and returns the
// result (design 2.2: the backends return their error).
func (cluster *Cluster) K8SUnprovisionDatabaseService(s *ServerMonitor) error {
	client, err := cluster.k8sBackend().Connect()
	if err != nil {
		return err
	}
	return cluster.k8sUnprovisionDatabaseServiceWithClient(client, s.Name)
}

// K8SRestartDatabaseServiceWaitRejoin mirrors StartDatabaseWaitRejoin's synchronization contract
// (spawn WaitRejoin, prime the need-config-fetch cookie, wait for rejoin completion) but drives the
// restart via K8SRestartDatabaseService -- lighter than the generic StopDatabaseService ->
// WaitDatabaseFailed -> StartDatabaseService dance (no explicit scale-to-0 step), though not
// zero-downtime: the database Deployment uses the Recreate strategy (issue #2389). RollingRestart
// no longer calls it: on Kubernetes it runs the stop, wait Failed, refresh,
// StartDatabaseWaitRejoin sequence it runs on OpenSVC (cluster_roll.go). WaitRejoin's completion
// signal fires from the monitoring loop observing PrevState==stateFailed, orchestrator-agnostic;
// the rollout wait is the positive confirmation the pod was genuinely replaced.
func (cluster *Cluster) K8SRestartDatabaseServiceWaitRejoin(server *ServerMonitor) error {
	wg2 := new(sync.WaitGroup)
	wg2.Add(1)
	go cluster.WaitRejoin(wg2)

	if cluster.Conf.ProvDbStartFetchConfig && server.HasNoConfigFetchCookie() {
		server.DelNoConfigFetchCookie()
	} else if !cluster.Conf.ProvDbStartFetchConfig && !server.HasNoConfigFetchCookie() {
		server.SetNoConfigFetchCookie()
	}

	err := cluster.K8SRestartDatabaseService(server)
	if err == nil {
		err = cluster.K8SWaitRolloutComplete(server)
	}
	wg2.Wait()
	return err
}

// The DBU resource sensor: the cadence and the states are the cluster's, the reads the backend's.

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

func (cluster *Cluster) k8sResourceSensorRuntimeIssue(ctx context.Context, client kubernetes.Interface, s *ServerMonitor) (k8sSensorRuntimeVerdict, string) {
	return cluster.k8sBackend().ResourceSensorRuntimeIssue(ctx, client, k8sSensorServer(s), k8sResourceSensorFreshnessWindow)
}

// The live Pod resize: the pending state lives on the server (and on the cluster, keyed by the
// server's id, across a monitor recreation); the backend patches and confirms.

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
// Requests/Limits baseline to resize from (k8sDatabaseContainerResources).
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

func (cluster *Cluster) k8sUnchangedLimitResult(server *ServerMonitor, limitMB int, grow bool) (bool, error) {
	return cluster.k8sBackend().UnchangedLimitResult(k8sResizeHandle{cluster, server}, limitMB, grow)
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
