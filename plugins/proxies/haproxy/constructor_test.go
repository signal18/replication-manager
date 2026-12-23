// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package haproxy

import (
	"testing"

	rmcluster "github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
)

// newTestCluster is the cluster package's test cluster (prov_k8s_test.go): a name and an empty
// configuration.
func newTestCluster(name string) *rmcluster.Cluster {
	return &rmcluster.Cluster{Name: name, Conf: &config.Config{}}
}

// The host suffix of the HAProxy constructor, moved with HAProxy from the cluster package
// (prov_k8s_test.go).

func TestNewHaproxyProxy_KubernetesFallsBackToClusterLocalWhenUnset(t *testing.T) {
	cluster := newTestCluster("clustera")
	cluster.Conf.ProvNetCNI = true
	cluster.Conf.ProvOrchestrator = config.ConstOrchestratorKubernetes
	cluster.Conf.ProvOrchestratorCluster = "" // never configured, same as the CLI default "local"

	prx := NewHaproxyProxy(0, cluster, "haproxy1")
	want := "haproxy1.clustera.svc.cluster.local"
	if prx.Host != want {
		t.Fatalf("expected %q, got %q", want, prx.Host)
	}
}

func TestNewHaproxyProxy_KubernetesFallsBackWhenLiteralCLIDefault(t *testing.T) {
	cluster := newTestCluster("clustera")
	cluster.Conf.ProvNetCNI = true
	cluster.Conf.ProvOrchestrator = config.ConstOrchestratorKubernetes
	cluster.Conf.ProvOrchestratorCluster = "local"

	prx := NewHaproxyProxy(0, cluster, "haproxy1")
	want := "haproxy1.clustera.svc.cluster.local"
	if prx.Host != want {
		t.Fatalf("expected the CLI default \"local\" to fall back to cluster.local, got %q (want %q)", prx.Host, want)
	}
}

func TestNewHaproxyProxy_KubernetesTracksConfiguredClusterDomain(t *testing.T) {
	cluster := newTestCluster("clustera")
	cluster.Conf.ProvNetCNI = true
	cluster.Conf.ProvOrchestrator = config.ConstOrchestratorKubernetes
	cluster.Conf.ProvOrchestratorCluster = "k8s.internal"

	prx := NewHaproxyProxy(0, cluster, "haproxy1")
	want := "haproxy1.clustera.svc.k8s.internal"
	if prx.Host != want {
		t.Fatalf("expected the host to track the configured cluster domain, got %q (want %q)", prx.Host, want)
	}
}

func TestNewHaproxyProxy_OpenSVCUnaffectedByKubernetesFallback(t *testing.T) {
	cluster := newTestCluster("clustera")
	cluster.Conf.ProvNetCNI = true
	cluster.Conf.ProvOrchestrator = config.ConstOrchestratorOpenSVC
	cluster.Conf.ProvOrchestratorCluster = "local"

	prx := NewHaproxyProxy(0, cluster, "haproxy1")
	want := "haproxy1.clustera.svc.local"
	if prx.Host != want {
		t.Fatalf("expected OpenSVC's raw, unfallback-ed suffix to be untouched, got %q (want %q)", prx.Host, want)
	}
}
