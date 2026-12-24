// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"time"

	k8sbackend "github.com/signal18/replication-manager/plugins/orchestrators/kubernetes"
	appsv1 "k8s.io/api/apps/v1"
	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/client-go/kubernetes"
)

// The names the cluster's Kubernetes tests call: each a thin wrapper of the backend
// (plugins/orchestrators/kubernetes), on the cluster the test builds. The backend's production
// path is the Service of cluster/orchestrator_seam_k8s.go.

// k8sServiceWith is the backend on a given client (a test's fake clientset).
func (cluster *Cluster) k8sServiceWith(client kubernetes.Interface) *k8sbackend.Orchestrator {
	return newK8sOrchestratorWith(cluster, "kubernetes", client).Orchestrator
}

func (cluster *Cluster) k8sDatabaseBackend() *k8sbackend.Backend {
	return cluster.k8sService().Backend(k8sbackend.ScopeDatabase)
}

func (cluster *Cluster) k8sProxyBackend() *k8sbackend.Backend {
	return cluster.k8sService().Backend(k8sbackend.ScopeProxy)
}

// The names of the backend the tests use.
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

	k8sLifecycleWaitTimeout   = k8sbackend.LifecycleWaitTimeout
	k8sRolloutCompleteTimeout = k8sbackend.RolloutCompleteTimeout
	k8sRolloutPollInterval    = k8sbackend.RolloutPollInterval
	k8sSensorHealthy          = k8sbackend.SensorHealthy
	k8sSensorUnconfirmed      = k8sbackend.SensorUnconfirmed
	k8sSensorBroken           = k8sbackend.SensorBroken
)

type (
	k8sPVCLayout            = k8sbackend.PVCLayout
	k8sProxyPortSpec        = k8sbackend.ProxyPortSpec
	k8sProxyNameCollision   = k8sbackend.ProxyNameCollision
	k8sStore                = k8sbackend.Store
	k8sSensorRuntimeVerdict = k8sbackend.SensorRuntimeVerdict
)

var (
	k8sAgentFromNode                 = k8sbackend.AgentFromNode
	k8sManifestYAMLOrError           = k8sbackend.ManifestYAMLOrError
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

// The nodes, the storage classes and the live manifests.

func (cluster *Cluster) k8sNodesFromClient(client kubernetes.Interface) ([]Agent, error) {
	return cluster.k8sService().NodesFromClient(client)
}

func (cluster *Cluster) K8SGetNodes() ([]Agent, error) { return cluster.k8sService().Nodes() }

func (cluster *Cluster) k8sStorageClassesFromClient(client kubernetes.Interface) ([]string, error) {
	return cluster.k8sBackend().StorageClassesFromClient(client)
}

func (cluster *Cluster) k8sDatabaseManifestsFromClient(client kubernetes.Interface, s *ServerMonitor) K8SDatabaseManifests {
	return cluster.k8sBackend().DatabaseManifestsFromClient(client, s.Name)
}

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
// renders the layout EnsureDatabasePVC read from the claim.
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

func (cluster *Cluster) k8sDatabaseContainerResources() apiv1.ResourceRequirements {
	return k8sbackend.DatabaseContainerResources(cluster.describeContainerResources())
}

func (cluster *Cluster) k8sAddEnginesBundle(dep *appsv1.Deployment, s *ServerMonitor) {
	cluster.k8sBackend().AddEnginesBundle(dep, cluster.describeDatabaseForKubernetes(s))
}

// k8sJobsKeyInUse says whether the database Deployment maps the jobs key: as OpenSVC, when
// replication-manager has a persistent key.
func (cluster *Cluster) k8sJobsKeyInUse() bool { return cluster.GetJobsKey() != "" }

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

func (cluster *Cluster) k8sProvisionProxyServiceWithClient(client kubernetes.Interface, prx DatabaseProxy) error {
	return cluster.k8sService().ProvisionProxyWithClient(client, k8sProxyHandle{cluster: cluster, prx: prx})
}

func (cluster *Cluster) k8sUnprovisionProxyServiceWithClient(client kubernetes.Interface, prx DatabaseProxy) error {
	return cluster.k8sBackend().UnprovisionProxy(client, cluster.describeProxyForKubernetes(prx))
}

func (cluster *Cluster) k8sStopProxyServiceWithClient(client kubernetes.Interface, name string) error {
	return cluster.k8sBackend().StopProxyDeployment(client, name)
}

func (cluster *Cluster) k8sStartProxyServiceWithClient(client kubernetes.Interface, name string) error {
	return cluster.k8sBackend().StartProxyDeployment(client, name)
}

// The Secret writes.

func (cluster *Cluster) k8sStore() *k8sStore { return cluster.k8sService().ClusterStore() }

func (cluster *Cluster) k8sEnsureDatabaseSecret(client kubernetes.Interface, password string) error {
	return cluster.k8sService().PublishDatabaseSecret(client, password)
}

func (cluster *Cluster) k8sPublishJobsKey(client kubernetes.Interface) error {
	return cluster.k8sService().PublishJobsKey(client)
}

func (cluster *Cluster) k8sRotatePasswordsWithClient(client kubernetes.Interface, password string) error {
	return cluster.k8sService().RotateDatabasePasswordWithClient(client, password)
}

// The database lifecycle on a given client.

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

func (cluster *Cluster) k8sFindDatabasePod(ctx context.Context, client kubernetes.Interface, s *ServerMonitor) (*apiv1.Pod, error) {
	return cluster.k8sBackend().FindDatabasePod(ctx, client, s.Name)
}

func (cluster *Cluster) k8sStopDatabaseServiceWithClient(client kubernetes.Interface, name string) error {
	return cluster.k8sBackend().StopDatabase(client, name)
}

func (cluster *Cluster) k8sStartDatabaseServiceWithClient(client kubernetes.Interface, name string) error {
	return cluster.k8sBackend().StartDatabase(client, name)
}

func (cluster *Cluster) k8sStartDatabaseServiceWithWait(client kubernetes.Interface, name string, timeout, poll time.Duration) error {
	return cluster.k8sBackend().StartDatabaseWithWait(client, name, timeout, poll)
}

func (cluster *Cluster) k8sContainerMemoryResourcesPatch(dep *appsv1.Deployment, name string) []map[string]interface{} {
	return k8sbackend.ContainerMemoryResourcesPatch(dep, name, cluster.describeContainerResources())
}

func (cluster *Cluster) k8sRestartDatabaseServiceWithClient(client kubernetes.Interface, name string) error {
	return cluster.k8sBackend().RestartDatabase(client, name, cluster.describeContainerResources())
}

func (cluster *Cluster) k8sWaitRolloutCompleteWithClient(client kubernetes.Interface, name string, timeout, pollInterval time.Duration) error {
	return cluster.k8sBackend().WaitRolloutComplete(client, name, timeout, pollInterval)
}

func (cluster *Cluster) k8sForceRepullDatabaseServiceWithClient(client kubernetes.Interface, name string) error {
	return cluster.k8sBackend().ForceRepullDatabase(client, name, cluster.describeContainerResources())
}

func (cluster *Cluster) k8sUpdateDatabaseServiceConfigWithClient(client kubernetes.Interface, name string, forcePull bool) error {
	return cluster.k8sUpdateDatabaseServiceConfigWithClientImage(client, name, forcePull, false)
}

func (cluster *Cluster) k8sUpdateDatabaseServiceConfigWithClientImage(client kubernetes.Interface, name string, forcePull bool, keepImage bool) error {
	return cluster.k8sBackend().UpdateDatabaseImage(client, name, cluster.deployImage(), cluster.describeContainerResources(), forcePull, keepImage)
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

// The resource sensor's runtime read.

func (cluster *Cluster) k8sResourceSensorRuntimeIssue(ctx context.Context, client kubernetes.Interface, s *ServerMonitor) (k8sSensorRuntimeVerdict, string) {
	return cluster.k8sBackend().ResourceSensorRuntimeIssue(ctx, client, k8sSensorServer(s), k8sResourceSensorFreshnessWindow)
}
