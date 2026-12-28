// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package kubernetes

import (
	"testing"

	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// --- the node discovery's safety (moved from the cluster package: no cluster needed) ---

func TestK8SAgentFromNode_NoAddresses(t *testing.T) {
	n := apiv1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
		Status: apiv1.NodeStatus{
			Addresses: nil, // node reporting no addresses must not panic
			Capacity: apiv1.ResourceList{
				apiv1.ResourceCPU:    resource.MustParse("2"),
				apiv1.ResourceMemory: resource.MustParse("4Gi"),
			},
			Allocatable: apiv1.ResourceList{
				apiv1.ResourceMemory: resource.MustParse("3Gi"),
			},
		},
	}

	agent, address, hostnameLabel := AgentFromNode(n)
	if address != "" {
		t.Fatalf("expected empty address for node with no reported addresses, got %q", address)
	}
	if agent.HostName != "node-1" {
		t.Fatalf("expected HostName to be preserved as the Kubernetes node name, got %q", agent.HostName)
	}
	if agent.CpuCores != 2 {
		t.Fatalf("expected 2 CPU cores, got %d", agent.CpuCores)
	}
	if hostnameLabel != "" {
		t.Fatalf("expected empty hostname label when the node has no labels, got %q", hostnameLabel)
	}
}

func TestK8SAgentFromNode_WithAddress(t *testing.T) {
	n := apiv1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "node-2",
			Labels: map[string]string{"kubernetes.io/hostname": "node-2-label"},
		},
		Status: apiv1.NodeStatus{
			Addresses: []apiv1.NodeAddress{{Type: apiv1.NodeInternalIP, Address: "10.0.0.5"}},
		},
	}
	_, address, hostnameLabel := AgentFromNode(n)
	if address != "10.0.0.5" {
		t.Fatalf("expected address 10.0.0.5, got %q", address)
	}
	if hostnameLabel != "node-2-label" {
		t.Fatalf("expected hostname label node-2-label, got %q", hostnameLabel)
	}
}
