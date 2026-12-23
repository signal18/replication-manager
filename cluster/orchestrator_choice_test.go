// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// #2657: which orchestrator a cluster deploys on is chosen by a holder of the cluster settings
// grant or of the provisioning settings grant (prov-settings); the rule does not reach the
// block's own keys (prov-orchestrator-cluster, prov-orchestrator-script), and a user without
// either grant is refused. The blocks themselves are the instance administrator's.
func TestACL_ChooseOrchestrator(t *testing.T) {
	cl := setupACLTestCluster()
	cl.APIUsers["prov"] = APIUser{User: "prov", Grants: map[string]bool{config.GrantProvSettings: true}}
	cl.APIUsers["settings"] = APIUser{User: "settings", Grants: map[string]bool{config.GrantClusterSettings: true}}
	cl.APIUsers["none"] = APIUser{User: "none", Grants: map[string]bool{config.GrantDBStart: true}}
	base := "/api/clusters/" + cl.Name + "/settings/actions/set/"
	choose := base + "prov-orchestrator/pve-lab"
	if !cl.IsURLPassACL("prov", choose, false) || !cl.IsURLPassACL("settings", choose, false) {
		t.Fatal("prov-settings and cluster-settings choose the orchestrator")
	}
	if cl.IsURLPassACL("none", choose, false) {
		t.Fatal("a user without either grant chose the orchestrator")
	}
	for _, u := range []string{base + "prov-orchestrator-cluster/x", base + "prov-orchestrator-script/eA=="} {
		if cl.IsURLPassACL("prov", u, false) {
			t.Fatalf("prov-settings must not reach %s", u)
		}
	}
	for _, u := range []string{"/api/orchestrators/pve-lab"} {
		if cl.IsURLPassACL("prov", u, false) || cl.IsURLPassACL("settings", u, false) {
			t.Fatalf("a cluster grant reached the blocks: %s", u)
		}
	}
}

// #2657: the orchestrator of a cluster with provisioned services changes only where the
// services stay where they are: the same type on a backend without hosts (an onpremise cluster
// attaching an onpremise block). Another type, or another block of a backend that drives the
// hosts, is refused until the services are unprovisioned; a cluster without provisioned
// services changes freely.
func TestOrchestratorChangeWithServices(t *testing.T) {
	blocks := map[string]*config.OrchestratorConfig{
		"op-blk":  {Name: "op-blk", Type: config.ConstOrchestratorOnPremise},
		"pve-lab": {Name: "pve-lab", Type: config.ConstOrchestratorProxmox},
	}
	cl := &Cluster{Name: "c", Conf: &config.Config{ProvOrchestrator: config.ConstOrchestratorOnPremise}}
	cl.Conf.SetOrchestratorBlocks(blocks)
	db := &ServerMonitor{Datadir: t.TempDir(), ClusterGroup: cl}
	cl.Servers = serverList{db}

	for _, v := range []string{"pve-lab", config.ConstOrchestratorOpenSVC, "op-blk"} {
		if err := cl.orchestratorChangeRefused(v); err != nil {
			t.Fatalf("no provisioned service: %s refused: %v", v, err)
		}
	}
	if err := os.WriteFile(filepath.Join(db.Datadir, "@cookie_prov"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !cl.hasProvisionedServices() {
		t.Fatal("the provision cookie is not seen")
	}
	if err := cl.orchestratorChangeRefused("op-blk"); err != nil {
		t.Fatalf("onpremise to an onpremise block, the hosts unchanged: %v", err)
	}
	if err := cl.orchestratorChangeRefused(config.ConstOrchestratorOnPremise); err != nil {
		t.Fatalf("the same value: %v", err)
	}
	for _, v := range []string{"pve-lab", config.ConstOrchestratorOpenSVC} {
		if err := cl.orchestratorChangeRefused(v); !errors.Is(err, ErrOrchestratorChangeWithServices) {
			t.Fatalf("another type under provisioned services: %s gave %v", v, err)
		}
	}
	// a backend that drives the hosts: another block is another infrastructure
	cl.Conf.ProvOrchestrator = config.ConstOrchestratorProxmox
	if err := cl.newOrchestratorList(); err != nil {
		t.Fatal(err)
	}
	if !cl.Orchestrator().Traits().HasHost {
		t.Skip("the proxmox backend is not built in this test cluster")
	}
	if err := cl.orchestratorChangeRefused("pve-lab"); !errors.Is(err, ErrOrchestratorChangeWithServices) {
		t.Fatalf("proxmox to a proxmox block under provisioned VMs: %v", err)
	}
}
