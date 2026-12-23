// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"fmt"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/credstore"
	k8sbackend "github.com/signal18/replication-manager/plugins/orchestrators/kubernetes"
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

func (o *k8sOrchestrator) ProvisionDatabaseService(server *ServerMonitor) error {
	return o.cluster.K8SProvisionDatabaseService(server)
}

func (o *k8sOrchestrator) UnprovisionDatabaseService(server *ServerMonitor) error {
	return o.cluster.K8SUnprovisionDatabaseService(server)
}

func (o *k8sOrchestrator) StartDatabaseService(server *ServerMonitor) error {
	return o.cluster.K8SStartDatabaseService(server)
}

func (o *k8sOrchestrator) StopDatabaseService(server *ServerMonitor) error {
	return o.cluster.K8SStopDatabaseService(server)
}

// RestartDatabaseService is the rolling pod replacement prov.go uses for a Kubernetes
// restart; node and rid have no meaning there.
func (o *k8sOrchestrator) RestartDatabaseService(server *ServerMonitor, node string, rid string) error {
	return o.cluster.K8SForceRepullDatabaseService(server)
}

func (o *k8sOrchestrator) UpdateDatabaseServiceConfig(server *ServerMonitor, forcePull bool) error {
	return o.cluster.K8SUpdateDatabaseServiceConfig(server, forcePull)
}

// RefreshDatabaseServiceDefinition is today's Deployment update: the image and its pull
// policy, not the full pod spec (#1775 lists the full spec as the gap to write).
func (o *k8sOrchestrator) RefreshDatabaseServiceDefinition(server *ServerMonitor, keepImage bool) error {
	return o.cluster.k8sUpdateDatabaseServiceConfigKeepImage(server, keepImage)
}

func (o *k8sOrchestrator) DatabaseServiceDefinition(server *ServerMonitor) ([]byte, error) {
	return json.Marshal(o.cluster.K8SGetDatabaseManifests(server))
}

func (o *k8sOrchestrator) ProvisionProxyService(prx DatabaseProxy) error {
	return o.cluster.K8SProvisionProxyService(prx)
}

func (o *k8sOrchestrator) UnprovisionProxyService(prx DatabaseProxy) error {
	return o.cluster.K8SUnprovisionProxyService(prx)
}

func (o *k8sOrchestrator) StartProxyService(prx DatabaseProxy) error {
	return o.cluster.K8SStartProxyService(prx)
}

func (o *k8sOrchestrator) StopProxyService(prx DatabaseProxy) error {
	return o.cluster.K8SStopProxyService(prx)
}

func (o *k8sOrchestrator) SecretStore() orchestratorStore { return o.cluster.k8sStore() }

// ServerSecretStore is the Secret repman-system in namespace.
func (o *k8sOrchestrator) ServerSecretStore(plugin string, namespace string) (credstore.StoreWriter, error) {
	if plugin != config.ConstSecretKvPluginKubernetes {
		return nil, errServerStoreOrchestrator
	}
	return &k8sStore{cluster: o.cluster, namespace: namespace, secret: config.ConstSecretKvKubernetesServerSecret, prefixed: true}, nil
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

// ResizeDatabaseCPU: the Pod resize patch carries the whole prov-db-* pair, so the cpu step lands
// with it; confirmation is asynchronous (completePendingK8sMemoryResize on the tick).
func (o *k8sOrchestrator) ResizeDatabaseCPU(server *ServerMonitor, grow bool) error {
	if _, err := o.cluster.resourceResizer().ConfigResize(server, grow); err != nil {
		return fmt.Errorf("Live cpu Pod resize failed on %s (DB tuning applied, container cap unchanged): %s", server.URL, err)
	}
	return nil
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
		Domain:                cluster.GetDomain(),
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

// k8sLog is the orchestrator module's logger the backend writes with.
func (cluster *Cluster) k8sLog(level string, format string, args ...interface{}) {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, level, format, args...)
}

// k8sBackend is the backend of one call.
func (cluster *Cluster) k8sBackend() *k8sbackend.Backend {
	return k8sbackend.New(cluster.k8sSettings(), cluster.k8sLog)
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
