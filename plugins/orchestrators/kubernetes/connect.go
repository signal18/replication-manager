// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package kubernetes

import (
	"context"
	"encoding/json"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kclient "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/yaml"
)

// ConnectAPI builds the clientset from the kubeconfig of the settings.
func (b *Backend) ConnectAPI() (*kclient.Clientset, error) {
	kconfig, err := clientcmd.BuildConfigFromFlags("", b.Settings.KubeConfig)
	if err != nil {
		b.Log(config.LvlErr, "Cannot load Kubernetes cluster config %s %s ", b.Settings.KubeConfig, err)
		return nil, err
	}
	clientset, err := kclient.NewForConfig(kconfig)
	if err != nil {
		b.Log(config.LvlErr, "Cannot init Kubernetes client API %s ", err)
		return nil, err
	}
	return clientset, err
}

// Connect is the client of a call: the injected one (Client), else the one built from the
// settings (ConnectAPI), whose failure is logged as every entry point logs it.
func (b *Backend) Connect() (kclient.Interface, error) {
	if b.Client != nil {
		return b.Client, nil
	}
	client, err := b.ConnectAPI()
	if err != nil {
		b.Log(config.LvlErr, "Cannot init Kubernetes client API %s ", err)
		return nil, err
	}
	return client, nil
}

// clientOrConnect is the injected client, else the one built from the settings (one log line
// on failure, the one ConnectAPI writes).
func (b *Backend) clientOrConnect() (kclient.Interface, error) {
	if b.Client != nil {
		return b.Client, nil
	}
	client, err := b.ConnectAPI()
	if err != nil {
		return nil, err
	}
	return client, nil
}

// AgentFromNode: Agent.HostName must stay the Kubernetes node name: GetAgentInOrchetrator
// matches operator-supplied prov-db-agents entries against it. hostnameLabel is the node's
// "kubernetes.io/hostname" label value, which is not guaranteed to equal n.Name and is what
// NodeSelector-based placement actually needs.
func AgentFromNode(n apiv1.Node) (agent orchestrators.Agent, address string, hostnameLabel string) {
	if len(n.Status.Addresses) > 0 {
		address = n.Status.Addresses[0].Address
	}
	agent.Id = n.Status.NodeInfo.MachineID
	agent.OsName = n.Status.NodeInfo.OperatingSystem
	agent.OsKernel = n.Status.NodeInfo.KernelVersion
	agent.CpuCores = n.Status.Capacity.Cpu().MilliValue() / 1000
	agent.MemBytes = n.Status.Capacity.Memory().Value()
	agent.MemFreeBytes = n.Status.Allocatable.Memory().Value()
	agent.HostName = n.Name
	return agent, address, n.Labels["kubernetes.io/hostname"]
}

// NodesFromClient lists the nodes as agents, with each node's "kubernetes.io/hostname" label
// by node name (the caller caches it for the placement).
func (b *Backend) NodesFromClient(client kclient.Interface) ([]orchestrators.Agent, map[string]string, error) {
	nodes, err := client.CoreV1().Nodes().List(context.TODO(), metav1.ListOptions{})
	if err != nil {
		b.Log(config.LvlErr, "Cannot list Kubernetes nodes %s ", err)
		return nil, nil, err
	}
	agents := []orchestrators.Agent{}
	hostnameLabels := make(map[string]string, len(nodes.Items))
	for _, n := range nodes.Items {
		data, _ := json.Marshal(n)
		b.Log(config.LvlInfo, "%s\n", data)
		agent, address, hostnameLabel := AgentFromNode(n)
		if address != "" {
			b.Log(config.LvlInfo, "IP %s ", address)
		} else {
			b.Log(config.LvlWarn, "Kubernetes node %s reports no addresses", n.Name)
		}
		agents = append(agents, agent)
		hostnameLabels[n.Name] = hostnameLabel
	}
	return agents, hostnameLabels, nil
}

// StorageClassesFromClient lists available StorageClass names, for the provisioning GUI's
// dropdown.
func (b *Backend) StorageClassesFromClient(client kclient.Interface) ([]string, error) {
	scs, err := client.StorageV1().StorageClasses().List(context.TODO(), metav1.ListOptions{})
	if err != nil {
		b.Log(config.LvlErr, "Cannot list Kubernetes storage classes %s ", err)
		return nil, err
	}
	names := make([]string, 0, len(scs.Items))
	for _, sc := range scs.Items {
		names = append(names, sc.Name)
	}
	return names, nil
}

// DatabaseManifests is the read-only, live-fetched counterpart to GetDatabaseServiceConfig
// (OpenSVC): OpenSVC's viewer shows the template repman would push, but Kubernetes has no
// equivalent single "service config" -- what's actually useful is what's actually running, so
// every field here is fetched live from the API server, not re-rendered from the builders
// (#1497 gap 6).
type DatabaseManifests struct {
	Deployment string `json:"deployment"`
	Service    string `json:"service"`
	PVC        string `json:"pvc"`
	Pods       string `json:"pods"`
}

// ManifestYAMLOrError marshals a live-fetched object to YAML for display, or renders the fetch
// error as a YAML comment -- NotFound is expected and common (e.g. no PVC yet on a server that
// failed provisioning before that step), so the GUI shows why a section is empty instead of a raw
// 500.
func ManifestYAMLOrError(obj interface{}, err error) string {
	if err != nil {
		return "# " + err.Error() + "\n"
	}
	b, merr := yaml.Marshal(obj)
	if merr != nil {
		return "# error rendering manifest: " + merr.Error() + "\n"
	}
	return string(b)
}

// DatabaseManifestsFromClient reads the live objects of the database service name: the names,
// namespace and selector here must match what the builders (DatabaseDeployment, DatabasePVC)
// create, or every section 404s against a genuinely-provisioned server.
func (b *Backend) DatabaseManifestsFromClient(client kclient.Interface, name string) DatabaseManifests {
	ns := b.Settings.Namespace

	dep, err := client.AppsV1().Deployments(ns).Get(context.TODO(), name, metav1.GetOptions{})
	if err == nil {
		dep.ManagedFields = nil
		dep.TypeMeta = metav1.TypeMeta{Kind: "Deployment", APIVersion: "apps/v1"}
	}
	deployment := ManifestYAMLOrError(dep, err)

	svc, err := client.CoreV1().Services(ns).Get(context.TODO(), name, metav1.GetOptions{})
	if err == nil {
		svc.ManagedFields = nil
		svc.TypeMeta = metav1.TypeMeta{Kind: "Service", APIVersion: "v1"}
	}
	service := ManifestYAMLOrError(svc, err)

	pvcName := ns + "-" + name + "-claim"
	pvc, err := client.CoreV1().PersistentVolumeClaims(ns).Get(context.TODO(), pvcName, metav1.GetOptions{})
	if err == nil {
		pvc.ManagedFields = nil
		pvc.TypeMeta = metav1.TypeMeta{Kind: "PersistentVolumeClaim", APIVersion: "v1"}
	}
	pvcYAML := ManifestYAMLOrError(pvc, err)

	pods, err := client.CoreV1().Pods(ns).List(context.TODO(), metav1.ListOptions{
		LabelSelector: "app=repication-manager,tag=" + name,
	})
	if err == nil {
		for i := range pods.Items {
			pods.Items[i].ManagedFields = nil
			pods.Items[i].TypeMeta = metav1.TypeMeta{Kind: "Pod", APIVersion: "v1"}
		}
		pods.TypeMeta = metav1.TypeMeta{Kind: "PodList", APIVersion: "v1"}
	}
	podsYAML := ManifestYAMLOrError(pods, err)

	return DatabaseManifests{
		Deployment: deployment,
		Service:    service,
		PVC:        pvcYAML,
		Pods:       podsYAML,
	}
}

// GetDatabaseManifests is the live-connecting wrapper -- a connection failure (kubeconfig
// unreachable, etc.) surfaces as an error comment in every section rather than an empty
// response, since the caller (the API handler) always returns 200 with this struct regardless.
func (b *Backend) GetDatabaseManifests(name string) DatabaseManifests {
	var client kclient.Interface = b.Client
	if client == nil {
		c, err := b.ConnectAPI()
		if err != nil {
			errText := "# " + err.Error() + "\n"
			return DatabaseManifests{Deployment: errText, Service: errText, PVC: errText, Pods: errText}
		}
		client = c
	}
	return b.DatabaseManifestsFromClient(client, name)
}
