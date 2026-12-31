// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/config"
)

// The OpenSVC-only traits stay OpenSVC's: a backend added later, or a change to one, does not
// take the paths they gate (the split path at creation, the app resource sensor) without a change
// here that says so. The app services are OpenSVC's and Kubernetes' (#2639).
func TestOrchestratorOpenSVCOnlyTraits(t *testing.T) {
	for _, typ := range []string{config.ConstOrchestratorOpenSVC, config.ConstOrchestratorKubernetes, config.ConstOrchestratorSlapOS,
		config.ConstOrchestratorLocalhost, config.ConstOrchestratorOnPremise, config.ConstOrchestratorProxmox, "", "unknown"} {
		c := &Cluster{Name: "c1", Conf: &config.Config{ProvOrchestrator: typ}}
		tr := c.Orchestrator().Traits()
		want := typ == config.ConstOrchestratorOpenSVC
		if tr.MakesDiskFS != want || tr.AppResourceSensor != want {
			t.Errorf("orchestrator %q: MakesDiskFS %v, AppResourceSensor %v, want %v", typ, tr.MakesDiskFS, tr.AppResourceSensor, want)
		}
		if want = want || typ == config.ConstOrchestratorKubernetes; tr.AppServices != want {
			t.Errorf("orchestrator %q: AppServices %v, want %v", typ, tr.AppServices, want)
		}
	}
}
