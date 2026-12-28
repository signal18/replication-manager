// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package proxysql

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

// Moved with ProxySQL from the cluster package (prx_postgres_config_test.go, prov_k8s_test.go).

// A dead former primary left ONLINE in the reader hostgroup is not an
// available reader.
func TestProxySQLAvailableReadersSkipFailed(t *testing.T) {
	prx := &ProxySQLProxy{}
	prx.BackendsRead = []rmcluster.Backend{
		{Host: "pg1", Status: rmcluster.StateMaster, PrxStatus: "ONLINE"},
		{Host: "pg2", Status: rmcluster.StateFailed, PrxStatus: "ONLINE"},
		{Host: "pg3", Status: rmcluster.StateSlave, PrxStatus: "SHUNNED"},
	}
	if n := prx.CountAvailableReaders(); n != 1 {
		t.Errorf("CountAvailableReaders = %d, want 1 (the failed one is not available)", n)
	}
	prx.BackendsRead = prx.BackendsRead[1:]
	if prx.HasAvailableReader() {
		t.Error("HasAvailableReader with only a failed ONLINE and a SHUNNED reader")
	}
}

// --- NewProxySQLProxy host suffix (plugins/proxies/proxysql): must share
// k8sClusterDomain's "local" -> "cluster.local" fallback on Kubernetes,
// like GetDomain() already does for the DB side, or the proxy's own host
// ends in ".svc.local" -- one ".svc." segment short of the real Service DNS
// name -- and CoreDNS never resolves it. Found via live kind testing: the
// Kubernetes Service itself resolved fine under its real name, but the
// proxy's own computed Host did not.

func TestNewProxySQLProxy_KubernetesFallsBackToClusterLocalWhenUnset(t *testing.T) {
	cluster := newTestCluster("clustera")
	cluster.Conf.ProvNetCNI = true
	cluster.Conf.ProvOrchestrator = config.ConstOrchestratorKubernetes
	cluster.Conf.ProvOrchestratorCluster = "" // never configured, same as the CLI default "local"

	prx := NewProxySQLProxy(0, cluster, "proxysql1")
	want := "proxysql1.clustera.svc.cluster.local"
	if prx.Host != want {
		t.Fatalf("expected %q, got %q", want, prx.Host)
	}
}

func TestNewProxySQLProxy_KubernetesFallsBackWhenLiteralCLIDefault(t *testing.T) {
	cluster := newTestCluster("clustera")
	cluster.Conf.ProvNetCNI = true
	cluster.Conf.ProvOrchestrator = config.ConstOrchestratorKubernetes
	cluster.Conf.ProvOrchestratorCluster = "local"

	prx := NewProxySQLProxy(0, cluster, "proxysql1")
	want := "proxysql1.clustera.svc.cluster.local"
	if prx.Host != want {
		t.Fatalf("expected the CLI default \"local\" to fall back to cluster.local, got %q (want %q)", prx.Host, want)
	}
}

func TestNewProxySQLProxy_KubernetesTracksConfiguredClusterDomain(t *testing.T) {
	cluster := newTestCluster("clustera")
	cluster.Conf.ProvNetCNI = true
	cluster.Conf.ProvOrchestrator = config.ConstOrchestratorKubernetes
	cluster.Conf.ProvOrchestratorCluster = "k8s.internal"

	prx := NewProxySQLProxy(0, cluster, "proxysql1")
	want := "proxysql1.clustera.svc.k8s.internal"
	if prx.Host != want {
		t.Fatalf("expected the host to track the configured cluster domain, got %q (want %q)", prx.Host, want)
	}
}

func TestNewProxySQLProxy_KubernetesHeadCluster(t *testing.T) {
	cluster := newTestCluster("clustera-child")
	cluster.Conf.ProvNetCNI = true
	cluster.Conf.ProvOrchestrator = config.ConstOrchestratorKubernetes
	cluster.Conf.ProvOrchestratorCluster = "cluster.local"
	cluster.Conf.ClusterHead = "clustera"

	prx := NewProxySQLProxy(0, cluster, "proxysql1")
	want := "proxysql1.clustera.svc.cluster.local"
	if prx.Host != want {
		t.Fatalf("expected the parent cluster's own name, got %q (want %q)", prx.Host, want)
	}
}

// OpenSVC must keep its original, unfallback-ed shape exactly -- this fix
// is Kubernetes-only, since OpenSVC doesn't share Kubernetes' CoreDNS
// "cluster.local" default and never had this fallback.
func TestNewProxySQLProxy_OpenSVCUnaffectedByKubernetesFallback(t *testing.T) {
	cluster := newTestCluster("clustera")
	cluster.Conf.ProvNetCNI = true
	cluster.Conf.ProvOrchestrator = config.ConstOrchestratorOpenSVC
	cluster.Conf.ProvOrchestratorCluster = "local"

	prx := NewProxySQLProxy(0, cluster, "proxysql1")
	want := "proxysql1.clustera.svc.local"
	if prx.Host != want {
		t.Fatalf("expected OpenSVC's raw, unfallback-ed suffix to be untouched, got %q (want %q)", prx.Host, want)
	}
}
