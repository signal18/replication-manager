// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package haproxy

import (
	"strings"
	"testing"

	rmcluster "github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/opensvc"
)

// Moved with HAProxy from the cluster package (prov_opensvc_haproxy_test.go).

// TestGetPodDockerHaproxyTemplateExternalCheckRunsCheckConfig guards against
// the same regression as
// TestOpenSVCGetHaproxyContainerSectionExternalCheckRunsCheckConfig above,
// but on the OTHER OpenSVC HAProxy provisioning path:
// OpenSVCProvisionProxyService (cluster/prov_opensvc_prx.go) calls
// OpenSVCGetHaproxyContainerSection only when ProvOpensvcUseCollectorAPI is
// false; when it's true, provisioning instead goes through
// GetHaproxyTemplate -> GetPodDockerHaproxyTemplate, which independently
// builds its own container#20 block and, before this fix, never checked
// HaproxyMode at all -- so a collector-API deployment could reproduce the
// exact incident (broken replicas never excluded from the write group) the
// other function was patched for.
func TestGetPodDockerHaproxyTemplateExternalCheckRunsCheckConfig(t *testing.T) {
	cluster := &rmcluster.Cluster{Name: "c1"}
	cluster.Conf = &config.Config{
		HaproxyMode: "externalcheck",
	}
	collector := opensvc.Collector{ProvProxMicroSrv: "docker"}

	vm := getPodDockerHaproxyTemplate(cluster, collector, "01")

	if !strings.Contains(vm, "entrypoint = /bin/sh") {
		t.Fatalf("GetPodDockerHaproxyTemplate() does not set entrypoint = /bin/sh for haproxy-mode=externalcheck:\n%s", vm)
	}
	wantCmd := `command = -c "exec haproxy -W -db -f /usr/local/etc/haproxy/haproxy_check.cfg"`
	if !strings.Contains(vm, wantCmd) {
		t.Fatalf("GetPodDockerHaproxyTemplate() does not contain %q for haproxy-mode=externalcheck:\n%s", wantCmd, vm)
	}
}

// TestGetPodDockerHaproxyTemplateRuntimeAPIUsesImageDefault is
// TestGetPodDockerHaproxyTemplateExternalCheckRunsCheckConfig's runtimeapi
// counterpart: the externalcheck-only override must not leak into
// haproxy-mode=runtimeapi, which needs the image's default entrypoint
// (haproxy.cfg, the file runtimeapi's Runtime API calls actually target).
func TestGetPodDockerHaproxyTemplateRuntimeAPIUsesImageDefault(t *testing.T) {
	cluster := &rmcluster.Cluster{Name: "c1"}
	cluster.Conf = &config.Config{
		HaproxyMode: "runtimeapi",
	}
	collector := opensvc.Collector{ProvProxMicroSrv: "docker"}

	vm := getPodDockerHaproxyTemplate(cluster, collector, "01")

	if strings.Contains(vm, "entrypoint =") || strings.Contains(vm, "command =") {
		t.Fatalf("GetPodDockerHaproxyTemplate() must not override entrypoint/command for haproxy-mode=runtimeapi:\n%s", vm)
	}
}

// TestGetPodDockerHaproxyTemplateStandbyUsesImageDefault is
// TestGetPodDockerHaproxyTemplateRuntimeAPIUsesImageDefault's
// haproxy-mode=standby counterpart -- see
// TestOpenSVCGetHaproxyContainerSectionStandbyUsesImageDefault for why.
func TestGetPodDockerHaproxyTemplateStandbyUsesImageDefault(t *testing.T) {
	cluster := &rmcluster.Cluster{Name: "c1"}
	cluster.Conf = &config.Config{
		HaproxyMode: "standby",
	}
	collector := opensvc.Collector{ProvProxMicroSrv: "docker"}

	vm := getPodDockerHaproxyTemplate(cluster, collector, "01")

	if strings.Contains(vm, "entrypoint =") || strings.Contains(vm, "command =") {
		t.Fatalf("GetPodDockerHaproxyTemplate() must not override entrypoint/command for haproxy-mode=standby:\n%s", vm)
	}
}
